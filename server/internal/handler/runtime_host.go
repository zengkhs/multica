package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Per-user runtime host provisioning — plan A, milestone M1 (docker driver).
//
// Lifecycle: SSO login (or the 60s reconciler) creates ONE container host per
// user for their primary workspace. The container receives a one-time
// bootstrap secret (SHA-256 hash at rest, 5-minute TTL) and exchanges it at
// POST /api/runtime-hosts/bootstrap for:
//   - an owner-bound PAT (the daemon registers runtimes as the user, private),
//   - a credential-gateway virtual key (LLM traffic authenticates to the
//     co-located gateway, which fetches short-lived vendor tokens from the
//     internal feed below — the refresh token NEVER leaves this server).
//
// The secret is consumed by a CAS inside the exchange transaction: a replay
// (or a second concurrent exchange) matches zero rows and gets 403. Recovery
// is always "recreate with fresh credentials": the reconciler inspects active
// hosts and re-provisions confirmed-dead ones, revoking the previous PAT.
//
// Credential egress points (all server-side, all audit-logged by fingerprint
// only): the bootstrap exchange (PAT + virtual key), the internal gateway
// feed (short-lived vendor access token, shared-secret authenticated), and
// the daemon feed (same short-lived token, owner-bound via DaemonAuth).

const (
	runtimeHostStatusProvisioning = "provisioning"
	runtimeHostStatusActive       = "active"
	runtimeHostStatusFailed       = "failed"
	runtimeHostStatusRecycled     = "recycled"

	runtimeHostBootstrapTTL   = 5 * time.Minute
	runtimeHostRetryBackoff   = 5 * time.Minute
	runtimeHostReconcileTick  = 60 * time.Second
	runtimeHostReconcileBatch = 50
	runtimeHostPATValidity    = 90 * 24 * time.Hour
	runtimeHostPATName        = "runtime-host"

	// runtimeHostDefaultIdleTTL is the task-idle window after which an active
	// host is reclaimed. Overridable via MULTICA_RUNTIME_HOST_IDLE_TTL; 0/off
	// disables reclamation entirely.
	runtimeHostDefaultIdleTTL = 168 * time.Hour

	runtimeHostDefaultNetwork = "multica-runtime-net"
	// The vendor CLI exposes its models under the built-in "codefree" provider
	// id; a custom provider id is not registered by the CLI's config loader.
	runtimeHostDefaultModel = "codefree/Qwen4-35B-A3B-TokenPlan"
	// HTTPS port of the co-located gateway's signed vendor facade.
	runtimeHostFacadePort = "8443"

	// runtimeHostDefaultCacheTTL is how long an unused toolchain download cache
	// bucket survives. Buckets are keyed by image, so a bucket only ages out
	// once no live container is refreshing its use stamp.
	runtimeHostDefaultCacheTTL = 168 * time.Hour
	// runtimeHostK8sWaitTimeout bounds how long EnsureContainer waits for a
	// created pod to reach Running before reporting failure (the docker
	// driver's start is synchronous; pod scheduling is not). A cold pull of a
	// ~2GB runtime-host image can take >90s on a busy node, so keep enough
	// headroom to avoid a spurious failed-mark plus 5-minute retry backoff.
	runtimeHostK8sWaitTimeout = 180 * time.Second
	// runtimeHostCacheMountTarget is where the shared cache bucket appears
	// inside the host container. The image's entrypoint reads MULTICA_CACHE_DIR.
	runtimeHostCacheMountTarget = "/multica-cache"
	// runtimeHostCacheStamp is the keep-alive file the container entrypoint
	// touches at start and hourly thereafter. Cleanup reads its mtime instead of
	// walking the cache tree, so a tick stays O(buckets).
	runtimeHostCacheStamp = ".multica-cache-used"

	// k8sRuntimeHostLabelKey marks runtime-host pods (and only them) so the
	// hostname topology-spread constraint can count peer hosts per node.
	k8sRuntimeHostLabelKey = "multica.runtime-host"
	// Default pod requests for runtime hosts. Without requests the scheduler
	// books a host pod as zero-cost, so LeastAllocated keeps choosing the same
	// node forever; modest requests are enough to make placement account for
	// hosts without throttling toolchain builds (no default limits: a tight
	// limit would OOM agent builds).
	k8sRuntimeHostDefaultCPURequest    = "100m"
	k8sRuntimeHostDefaultMemoryRequest = "256Mi"
)

// RuntimeHostMount is a bind mount attached to a host container. Source is an
// absolute path on the Docker host (the engine resolves it there, not inside
// the server container), Target an absolute path inside the container.
type RuntimeHostMount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// runtimeHostBinds renders mounts as Engine API Binds strings. Kept separate
// from EnsureContainer so the rendering is unit-testable without an engine.
func runtimeHostBinds(mounts []RuntimeHostMount) []string {
	if len(mounts) == 0 {
		return nil
	}
	binds := make([]string, 0, len(mounts))
	for _, m := range mounts {
		if m.Source == "" || m.Target == "" {
			continue
		}
		bind := m.Source + ":" + m.Target
		if m.ReadOnly {
			bind += ":ro"
		}
		binds = append(binds, bind)
	}
	return binds
}

// RuntimeHostContainerSpec is the driver-neutral description of one host.
type RuntimeHostContainerSpec struct {
	Name       string
	Image      string
	Env        []string
	Labels     map[string]string
	Network    string
	ExtraHosts []string // "host:ip" entries appended to /etc/hosts
	Mounts     []RuntimeHostMount
}

// RuntimeHostDriver abstracts the container engine so tests (and later the
// CCSE pod driver) can substitute the docker implementation.
type RuntimeHostDriver interface {
	// EnsureContainer (re)creates the container from scratch and starts it.
	EnsureContainer(ctx context.Context, spec RuntimeHostContainerSpec) error
	// ContainerRunning reports false with nil error when the container is
	// absent; a non-nil error means "unknown" and must NOT trigger teardown.
	ContainerRunning(ctx context.Context, name string) (bool, error)
	RemoveContainer(ctx context.Context, name string) error
}

// DockerDriver talks to the Engine API over the mounted unix socket using
// only the standard library (no docker SDK dependency).
type DockerDriver struct {
	client *http.Client
}

func NewDockerDriver(socketPath string) *DockerDriver {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = "/var/run/docker.sock"
	}
	return &DockerDriver{client: &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socketPath)
			},
		},
	}}
}

func (d *DockerDriver) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// dockerErrorMessage extracts the engine's human-readable error, truncated.
// Response bodies never contain our request env (secrets), so this is safe.
func dockerErrorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		if len(e.Message) > 200 {
			return e.Message[:200]
		}
		return e.Message
	}
	return ""
}

func (d *DockerDriver) removeByName(ctx context.Context, name string) error {
	status, body, err := d.do(ctx, http.MethodDelete, "/v1.41/containers/"+url.PathEscape(name)+"?force=true&v=true", nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || status == http.StatusNoContent {
		return nil
	}
	return fmt.Errorf("docker remove %s: %d %s", name, status, dockerErrorMessage(body))
}

func (d *DockerDriver) EnsureContainer(ctx context.Context, spec RuntimeHostContainerSpec) error {
	// Recreate from scratch: a stale container may hold a consumed bootstrap
	// secret or a revoked PAT; recovery always means fresh credentials.
	if err := d.removeByName(ctx, spec.Name); err != nil {
		return err
	}
	hostConfig := map[string]any{
		"NetworkMode": spec.Network,
		"ExtraHosts":  spec.ExtraHosts,
	}
	if binds := runtimeHostBinds(spec.Mounts); len(binds) > 0 {
		hostConfig["Binds"] = binds
	}
	body := map[string]any{
		"Image":      spec.Image,
		"Env":        spec.Env,
		"Labels":     spec.Labels,
		"HostConfig": hostConfig,
	}
	createPath := "/v1.41/containers/create?name=" + url.QueryEscape(spec.Name)
	var created struct {
		Id string `json:"Id"`
	}
	status, respBody, err := d.do(ctx, http.MethodPost, createPath, body)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		// Name raced with another provisioner; remove and retry once.
		if err := d.removeByName(ctx, spec.Name); err != nil {
			return err
		}
		status, respBody, err = d.do(ctx, http.MethodPost, createPath, body)
		if err != nil {
			return err
		}
	}
	if status != http.StatusCreated {
		return fmt.Errorf("docker create %s: %d %s", spec.Name, status, dockerErrorMessage(respBody))
	}
	if err := json.Unmarshal(respBody, &created); err != nil || created.Id == "" {
		return fmt.Errorf("docker create %s: malformed response", spec.Name)
	}
	status, respBody, err = d.do(ctx, http.MethodPost, "/v1.41/containers/"+created.Id+"/start", nil)
	if err != nil {
		return err
	}
	if status != http.StatusNoContent && status != http.StatusNotModified {
		return fmt.Errorf("docker start %s: %d %s", spec.Name, status, dockerErrorMessage(respBody))
	}
	return nil
}

func (d *DockerDriver) ContainerRunning(ctx context.Context, name string) (bool, error) {
	status, body, err := d.do(ctx, http.MethodGet, "/v1.41/containers/"+url.PathEscape(name)+"/json", nil)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound {
		return false, nil
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("docker inspect %s: %d %s", name, status, dockerErrorMessage(body))
	}
	var insp struct {
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
	}
	if err := json.Unmarshal(body, &insp); err != nil {
		return false, err
	}
	return insp.State.Running, nil
}

func (d *DockerDriver) RemoveContainer(ctx context.Context, name string) error {
	return d.removeByName(ctx, name)
}

// K8sDriver drives the Kubernetes API server to create/delete runtime-host
// Pods — the CCSE counterpart of DockerDriver. Like DockerDriver it uses
// only the standard library: the in-cluster service account token
// authenticates against the API server, and an explicit host+token pair
// (MULTICA_RUNTIME_HOST_K8S_HOST / _TOKEN) serves out-of-cluster deployments
// and tests.
//
// The backend ServiceAccount needs pods create/get/list/delete in the target
// namespace; deployments using this driver must grant it (the docker socket
// mount is no longer involved). Docker-only spec fields map as follows:
// Network is ignored (pods use cluster networking), ExtraHosts become pod
// hostAliases, and Mounts bind host paths that do not exist in a pod — each
// mount becomes an ephemeral emptyDir volume, so MULTICA_CACHE_DIR still
// resolves inside the pod but does not share buckets across hosts. Setting
// CachePVC backs the shared cache mount with a ReadWriteMany claim instead;
// any other persistent storage remains a deployment-layer concern.
type K8sDriver struct {
	client    *http.Client
	host      string // API server base URL, e.g. https://10.96.0.1:443
	token     string // bearer token; empty means unauthenticated
	namespace string
	// CachePVC, when set, backs the shared toolchain-cache mount with this
	// claim instead of an ephemeral emptyDir. The claim must be ReadWriteMany
	// so hosts on different nodes share one bucket set.
	CachePVC string
	// NodeSelector pins runtime pods to matching nodes (gray rollout: keep
	// hosts on nodes with verified registry access, mirroring the docker
	// driver's single-host placement). Nil schedules anywhere.
	NodeSelector map[string]string
	// Resources are the container requests/limits applied to every host pod.
	// Requests make the scheduler's LeastAllocated scoring see the host's
	// footprint, so hosts stop piling onto whichever node is least loaded by
	// other workloads. Nil omits the field (scheduler books the pod as free).
	Resources *k8sResourceRequirements
	// SpreadHosts adds a soft hostname topology-spread constraint so host pods
	// are distributed across nodes even when resource scoring ties. Soft
	// (ScheduleAnyway) keeps provisioning working on a single-node cluster.
	SpreadHosts bool
	// waitTimeout bounds the pod-scheduling wait inside EnsureContainer.
	// Zero selects runtimeHostK8sWaitTimeout; tests shorten it.
	waitTimeout time.Duration
}

// NewK8sDriver builds a driver for the API server at host. An empty host falls
// back to the in-cluster configuration (service account token); an empty
// namespace defaults to "default".
func NewK8sDriver(host, token, namespace string) *K8sDriver {
	d := &K8sDriver{
		// Default client always exists: a nil client would panic on the first
		// API call instead of surfacing a clean error.
		client:      &http.Client{Timeout: 30 * time.Second},
		namespace:   namespace,
		waitTimeout: runtimeHostK8sWaitTimeout,
	}
	if host != "" {
		d.host = host
		d.token = token
		return d
	}
	host, token = k8sInClusterToken()
	d.host, d.token = host, token
	if d.namespace == "" {
		d.namespace = "default"
	}
	// In-cluster: verify the API server against the cluster CA injected into
	// every pod. The system roots do not trust the internal CA, so skipping
	// verification is not an option — a misconfigured trust chain here would
	// silently accept any certificate on this channel. A missing/unreadable
	// CA keeps the default client: calls then fail with a clean TLS error.
	if pool, err := k8sInClusterCAPool(); err == nil {
		d.client = &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool},
			},
		}
	} else {
		slog.Warn("k8s driver: cluster CA unavailable; API calls will fail TLS verification",
			"error", err)
	}
	return d
}

// k8sInClusterCAPool loads the cluster CA certificate injected into every pod.
func k8sInClusterCAPool() (*x509.CertPool, error) {
	b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("service account CA is not a PEM certificate")
	}
	return pool, nil
}

// k8sInClusterToken resolves the in-cluster service account credentials.
func k8sInClusterToken() (host, token string) {
	h, p := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if h == "" || p == "" {
		return "", ""
	}
	base := "https://" + net.JoinHostPort(h, p)
	if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/token"); err == nil {
		return base, string(b)
	}
	return base, ""
}

func (d *K8sDriver) podPath(name string) string {
	return "/api/v1/namespaces/" + url.PathEscape(d.namespace) + "/pods/" + url.PathEscape(name)
}

func (d *K8sDriver) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, d.host+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if d.token != "" {
		req.Header.Set("Authorization", "Bearer "+d.token)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// k8sErrorMessage extracts the API server's human-readable error, truncated.
func k8sErrorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		if len(e.Message) > 200 {
			return e.Message[:200]
		}
		return e.Message
	}
	return ""
}

type k8sEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type k8sVolumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

type k8sVolume struct {
	Name     string              `json:"name"`
	EmptyDir *struct{}           `json:"emptyDir,omitempty"`
	PVC      *k8sPVCVolumeSource `json:"persistentVolumeClaim,omitempty"`
}

// k8sPVCVolumeSource mounts a pre-provisioned claim (shared toolchain cache).
type k8sPVCVolumeSource struct {
	ClaimName string `json:"claimName"`
	ReadOnly  bool   `json:"readOnly,omitempty"`
}

type k8sHostAlias struct {
	IP        string   `json:"ip"`
	Hostnames []string `json:"hostnames"`
}

type k8sContainer struct {
	Name         string                   `json:"name"`
	Image        string                   `json:"image"`
	Env          []k8sEnvVar              `json:"env,omitempty"`
	VolumeMounts []k8sVolumeMount         `json:"volumeMounts,omitempty"`
	Resources    *k8sResourceRequirements `json:"resources,omitempty"`
}

// k8sResourceRequirements mirrors the PodSpec resources block. Keys are
// resource names ("cpu", "memory"), values are Kubernetes quantities.
type k8sResourceRequirements struct {
	Requests map[string]string `json:"requests,omitempty"`
	Limits   map[string]string `json:"limits,omitempty"`
}

type k8sLabelSelector struct {
	MatchLabels map[string]string `json:"matchLabels,omitempty"`
}

// k8sTopologySpreadConstraint mirrors the PodSpec topologySpreadConstraints
// entry used to spread runtime hosts across nodes.
type k8sTopologySpreadConstraint struct {
	MaxSkew           int32             `json:"maxSkew"`
	TopologyKey       string            `json:"topologyKey"`
	WhenUnsatisfiable string            `json:"whenUnsatisfiable"`
	LabelSelector     *k8sLabelSelector `json:"labelSelector,omitempty"`
}

type k8sPodCreate struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels,omitempty"`
	} `json:"metadata"`
	Spec struct {
		RestartPolicy             string                        `json:"restartPolicy"`
		Containers                []k8sContainer                `json:"containers"`
		Volumes                   []k8sVolume                   `json:"volumes,omitempty"`
		HostAliases               []k8sHostAlias                `json:"hostAliases,omitempty"`
		NodeSelector              map[string]string             `json:"nodeSelector,omitempty"`
		TopologySpreadConstraints []k8sTopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`
	} `json:"spec"`
}

// k8sVolumeName derives a DNS-safe volume name from a mount target.
func k8sVolumeName(mountPath string) string {
	s := strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(strings.Trim(mountPath, "/-"))
	if s == "" {
		s = "root"
	}
	return "mount-" + s
}

// k8sHostAliases converts docker-style "host:ip" ExtraHosts entries into pod
// hostAliases, grouping hostnames by IP and skipping malformed entries.
func k8sHostAliases(extraHosts []string) []k8sHostAlias {
	var out []k8sHostAlias
	idx := map[string]int{}
	for _, entry := range extraHosts {
		host, ip, ok := strings.Cut(entry, ":")
		if !ok || host == "" || ip == "" {
			continue
		}
		if i, seen := idx[ip]; seen {
			out[i].Hostnames = append(out[i].Hostnames, host)
			continue
		}
		idx[ip] = len(out)
		out = append(out, k8sHostAlias{IP: ip, Hostnames: []string{host}})
	}
	return out
}

// k8sNodeSelector parses "k=v,k2=v2" into a pod nodeSelector. Malformed or
// empty entries are skipped; an empty result returns nil (schedule anywhere).
func k8sNodeSelector(raw string) map[string]string {
	out := map[string]string{}
	for _, entry := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(entry, "=")
		if k = strings.TrimSpace(k); !ok || k == "" || strings.TrimSpace(v) == "" {
			continue
		}
		out[k] = strings.TrimSpace(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// configureK8sDriverFromEnv applies the scheduling knobs shared by the
// primary and fallback K8s drivers:
//
//	MULTICA_RUNTIME_HOST_K8S_NODE_SELECTOR  pin hosts to matching nodes
//	MULTICA_RUNTIME_HOST_K8S_CPU_REQUEST    requests.cpu    (default 100m)
//	MULTICA_RUNTIME_HOST_K8S_CPU_LIMIT      limits.cpu      (default unset)
//	MULTICA_RUNTIME_HOST_K8S_MEMORY_REQUEST requests.memory (default 256Mi)
//	MULTICA_RUNTIME_HOST_K8S_MEMORY_LIMIT   limits.memory   (default unset)
//	MULTICA_RUNTIME_HOST_K8S_SPREAD         spread hosts across nodes (default on; 0/off disables)
func configureK8sDriverFromEnv(d *K8sDriver) {
	d.NodeSelector = k8sNodeSelector(os.Getenv("MULTICA_RUNTIME_HOST_K8S_NODE_SELECTOR"))
	d.Resources = k8sRuntimeHostResourcesFromEnv()
	d.SpreadHosts = runtimeHostK8sSpreadFromEnv(os.Getenv("MULTICA_RUNTIME_HOST_K8S_SPREAD"))
}

// k8sRuntimeHostResourcesFromEnv builds the host pod resources block. An
// empty request falls back to the modest default so the scheduler accounts
// for the pod; an empty limit is omitted (no throttling / OOM cap).
func k8sRuntimeHostResourcesFromEnv() *k8sResourceRequirements {
	req := map[string]string{}
	if v := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_CPU_REQUEST")); v != "" {
		req["cpu"] = v
	} else {
		req["cpu"] = k8sRuntimeHostDefaultCPURequest
	}
	if v := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_MEMORY_REQUEST")); v != "" {
		req["memory"] = v
	} else {
		req["memory"] = k8sRuntimeHostDefaultMemoryRequest
	}
	limits := map[string]string{}
	if v := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_CPU_LIMIT")); v != "" {
		limits["cpu"] = v
	}
	if v := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_MEMORY_LIMIT")); v != "" {
		limits["memory"] = v
	}
	res := &k8sResourceRequirements{Requests: req}
	if len(limits) > 0 {
		res.Limits = limits
	}
	return res
}

// runtimeHostK8sSpreadFromEnv parses MULTICA_RUNTIME_HOST_K8S_SPREAD. Spread
// is on by default (the pre-spread behaviour pinned every host to whichever
// node scored least loaded); 0/false/off disables it.
func runtimeHostK8sSpreadFromEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "off", "no", "disabled":
		return false
	}
	return true
}

func (d *K8sDriver) removePod(ctx context.Context, name string) error {
	status, body, err := d.do(ctx, http.MethodDelete, d.podPath(name)+"?propagation=Background", nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound || status == http.StatusNoContent || status == http.StatusOK {
		return nil
	}
	return fmt.Errorf("k8s delete pod %s: %d %s", name, status, k8sErrorMessage(body))
}

func (d *K8sDriver) EnsureContainer(ctx context.Context, spec RuntimeHostContainerSpec) error {
	// Recreate from scratch: a stale pod may hold a consumed bootstrap
	// secret or a revoked PAT; recovery always means fresh credentials.
	if err := d.removePod(ctx, spec.Name); err != nil {
		return err
	}
	pod := k8sPodCreate{APIVersion: "v1", Kind: "Pod"}
	pod.Metadata.Name = spec.Name
	pod.Metadata.Labels = spec.Labels
	if pod.Metadata.Labels == nil {
		pod.Metadata.Labels = map[string]string{}
	}
	if d.SpreadHosts {
		// The spread constraint counts pods by this label; make sure the pod
		// carries it even when the caller did not set it.
		if pod.Metadata.Labels[k8sRuntimeHostLabelKey] == "" {
			pod.Metadata.Labels[k8sRuntimeHostLabelKey] = "true"
		}
		pod.Spec.TopologySpreadConstraints = []k8sTopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       "kubernetes.io/hostname",
			WhenUnsatisfiable: "ScheduleAnyway",
			LabelSelector: &k8sLabelSelector{MatchLabels: map[string]string{
				k8sRuntimeHostLabelKey: "true",
			}},
		}}
	}
	pod.Spec.RestartPolicy = "Never"
	pod.Spec.HostAliases = k8sHostAliases(spec.ExtraHosts)
	pod.Spec.NodeSelector = d.NodeSelector
	c := k8sContainer{Name: "runtime-host", Image: spec.Image, Resources: d.Resources}
	for _, e := range spec.Env {
		name, value, _ := strings.Cut(e, "=")
		c.Env = append(c.Env, k8sEnvVar{Name: name, Value: value})
	}
	seenVolumes := map[string]bool{}
	for _, m := range spec.Mounts {
		vname := k8sVolumeName(m.Target)
		if seenVolumes[vname] {
			continue
		}
		seenVolumes[vname] = true
		vol := k8sVolume{Name: vname, EmptyDir: &struct{}{}}
		if m.Target == runtimeHostCacheMountTarget && d.CachePVC != "" {
			vol = k8sVolume{Name: vname, PVC: &k8sPVCVolumeSource{ClaimName: d.CachePVC, ReadOnly: m.ReadOnly}}
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, vol)
		c.VolumeMounts = append(c.VolumeMounts, k8sVolumeMount{Name: vname, MountPath: m.Target, ReadOnly: m.ReadOnly})
	}
	pod.Spec.Containers = []k8sContainer{c}
	body, err := json.Marshal(pod)
	if err != nil {
		return err
	}
	createPath := "/api/v1/namespaces/" + url.PathEscape(d.namespace) + "/pods"
	status, respBody, err := d.do(ctx, http.MethodPost, createPath, body)
	if err != nil {
		return err
	}
	if status == http.StatusConflict {
		// Name raced with another provisioner; remove and retry once.
		if err := d.removePod(ctx, spec.Name); err != nil {
			return err
		}
		status, respBody, err = d.do(ctx, http.MethodPost, createPath, body)
		if err != nil {
			return err
		}
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return fmt.Errorf("k8s create pod %s: %d %s", spec.Name, status, k8sErrorMessage(respBody))
	}
	return d.waitPodRunning(ctx, spec.Name)
}

// waitPodRunning polls the pod phase until Running, a terminal phase, or the
// wait timeout. A pod that never schedules fails the provisioning attempt;
// markHostFailed's backoff retries it on a later tick.
func (d *K8sDriver) waitPodRunning(ctx context.Context, name string) error {
	timeout := d.waitTimeout
	if timeout <= 0 {
		timeout = runtimeHostK8sWaitTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		status, body, err := d.do(ctx, http.MethodGet, d.podPath(name), nil)
		if err != nil {
			return err
		}
		if status == http.StatusNotFound {
			return fmt.Errorf("k8s pod %s vanished while scheduling", name)
		}
		if status != http.StatusOK {
			return fmt.Errorf("k8s get pod %s: %d %s", name, status, k8sErrorMessage(body))
		}
		var pod struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		}
		if err := json.Unmarshal(body, &pod); err != nil {
			return err
		}
		switch pod.Status.Phase {
		case "Running":
			return nil
		case "Failed", "Succeeded":
			return fmt.Errorf("k8s pod %s reached terminal phase %s", name, pod.Status.Phase)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("k8s pod %s not Running after %s", name, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (d *K8sDriver) ContainerRunning(ctx context.Context, name string) (bool, error) {
	status, body, err := d.do(ctx, http.MethodGet, d.podPath(name), nil)
	if err != nil {
		return false, err
	}
	if status == http.StatusNotFound {
		return false, nil
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("k8s get pod %s: %d %s", name, status, k8sErrorMessage(body))
	}
	var pod struct {
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &pod); err != nil {
		return false, err
	}
	// Present but not Running (Pending/Failed/Succeeded) reports false with
	// nil error, mirroring DockerDriver: only an engine error is "unknown".
	return pod.Status.Phase == "Running", nil
}

func (d *K8sDriver) RemoveContainer(ctx context.Context, name string) error {
	return d.removePod(ctx, name)
}

// RuntimeHostProvisioner owns the container lifecycle. nil on the Handler
// means the feature is off and every call site stays inert.
type RuntimeHostProvisioner struct {
	DB         dbExecutor
	Queries    *db.Queries
	PATCache   *auth.PATCache
	Driver     RuntimeHostDriver
	DriverName string // 'docker' | 'k8s' — persisted in runtime_host.driver
	// FallbackDriver serves existing rows provisioned with the OTHER engine
	// during a gray rollout: switching the default driver must not tear down
	// live hosts. Automatic paths keep a row on its recorded driver; only
	// user intent (force rebuild, recycled-host revival) adopts the default.
	FallbackDriver     RuntimeHostDriver
	FallbackDriverName string
	// CachePVC mirrors K8sDriver.CachePVC for the mount decision in
	// attachCacheMount (k8s only; empty elsewhere).
	CachePVC          string
	Image             string
	Network           string
	ServerURL         string // host → server base URL (container network)
	GatewayURL        string // host → credential gateway base URL; empty = no LLM gateway
	GatewayAdminToken string
	FacadeURL         string // host → signed vendor facade (HTTPS); empty = derive from GatewayURL
	Model             string
	ExtraHosts        []string
	// ProxyEnv carries the backend's outbound proxy variables (HTTP_PROXY,
	// HTTPS_PROXY, NO_PROXY and lowercase variants) into each host container.
	ProxyEnv   []string
	HTTPClient *http.Client
	// IdleTTL is the task-idle window before an active host is reclaimed.
	// Zero disables the reaper; the reconciler's provisioning path is unaffected.
	IdleTTL time.Duration
	// CacheDir is the host-side root for shared toolchain download caches.
	// Empty disables the cache mount entirely. The server must see this path at
	// the same absolute location the Docker engine resolves it, because the
	// reaper manages the buckets directly.
	CacheDir string
	// CacheTTL is how long an unused cache bucket survives. Zero disables the
	// reaper but leaves the mount in place.
	CacheTTL time.Duration
}

// runtimeHostProxyEnv returns the outbound proxy variables inherited by the
// backend process, to be passed into each runtime-host container. Standard
// toolchains (curl, mise, git, Go, Node) honor these names; NO_PROXY keeps
// srdcloud.cn and in-cluster services direct so研发云 Git/API traffic is not
// routed through the proxy. Lowercase variants are included for tools that
// only consult them. Empty/unset variables are omitted.
func runtimeHostProxyEnv() []string {
	names := []string{
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		"http_proxy", "https_proxy", "no_proxy",
	}
	var env []string
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// NewRuntimeHostProvisionerFromEnv builds the provisioner when the deployment
// opts in (MULTICA_RUNTIME_HOST_DRIVER=docker + image + server URL). Any
// missing prerequisite disables the feature with one log line; SSO login is
// never affected.
func NewRuntimeHostProvisionerFromEnv(h *Handler) *RuntimeHostProvisioner {
	driver := strings.ToLower(strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_DRIVER")))
	if driver == "" {
		return nil
	}
	var driverImpl RuntimeHostDriver
	switch driver {
	case "docker":
		driverImpl = NewDockerDriver(os.Getenv("MULTICA_RUNTIME_HOST_SOCKET"))
	case "k8s":
		driverImpl = NewK8sDriver(
			strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_HOST")),
			os.Getenv("MULTICA_RUNTIME_HOST_K8S_TOKEN"),
			strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_NAMESPACE")),
		)
		configureK8sDriverFromEnv(driverImpl.(*K8sDriver))
	default:
		slog.Warn("runtime host provisioning disabled: unknown driver", "driver", driver)
		return nil
	}
	// Gray rollout: keep the other engine available so existing rows stay on
	// the driver they were provisioned with until rebuilt or recycled.
	var fallback RuntimeHostDriver
	fallbackName := ""
	switch driver {
	case "docker":
		fallback = NewK8sDriver(
			strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_HOST")),
			os.Getenv("MULTICA_RUNTIME_HOST_K8S_TOKEN"),
			strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_NAMESPACE")),
		)
		configureK8sDriverFromEnv(fallback.(*K8sDriver))
		fallbackName = "k8s"
	case "k8s":
		fallback = NewDockerDriver(os.Getenv("MULTICA_RUNTIME_HOST_SOCKET"))
		fallbackName = "docker"
	}
	image := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_IMAGE"))
	serverURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_SERVER_URL")), "/")
	if image == "" || serverURL == "" || h.DB == nil || h.Queries == nil {
		slog.Warn("runtime host provisioning disabled: prerequisites missing",
			"image_configured", image != "", "server_url_configured", serverURL != "")
		return nil
	}
	gatewayURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MULTICA_CREDENTIAL_GATEWAY_URL")), "/")
	gatewayAdmin := os.Getenv("MULTICA_CREDENTIAL_GATEWAY_ADMIN_TOKEN")
	if gatewayURL != "" && gatewayAdmin == "" {
		slog.Warn("runtime host provisioning disabled: gateway url set without admin token")
		return nil
	}
	network := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_NETWORK"))
	if network == "" {
		network = runtimeHostDefaultNetwork
	}
	facadeURL := strings.TrimRight(strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_FACADE_URL")), "/")
	if facadeURL == "" && gatewayURL != "" {
		facadeURL = runtimeHostFacadeURL(gatewayURL)
	}
	model := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_MODEL"))
	if model == "" {
		model = runtimeHostDefaultModel
	}
	var extraHosts []string
	for _, entry := range strings.Split(os.Getenv("MULTICA_RUNTIME_HOST_EXTRA_HOSTS"), ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			extraHosts = append(extraHosts, entry)
		}
	}
	idleTTL := runtimeHostIdleTTLFromEnv(os.Getenv("MULTICA_RUNTIME_HOST_IDLE_TTL"))
	cacheDir, cacheTTL := runtimeHostCacheConfigFromEnv()
	cachePVC := ""
	if driver == "k8s" {
		cachePVC = strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_K8S_CACHE_PVC"))
		if cachePVC != "" {
			driverImpl.(*K8sDriver).CachePVC = cachePVC
			// The claim lives in the cluster, not on the server's filesystem:
			// the host-side bucket reaper cannot manage it and must stay off.
			cacheDir = ""
		}
	}
	slog.Info("runtime host provisioning enabled",
		"driver", driver, "image", image, "network", network, "gateway_configured", gatewayURL != "",
		"idle_ttl", idleTTL.String(), "cache_dir", cacheDir, "cache_ttl", cacheTTL.String(),
		"cache_pvc", cachePVC)
	return &RuntimeHostProvisioner{
		DB:                 h.DB,
		Queries:            h.Queries,
		PATCache:           h.PATCache,
		Driver:             driverImpl,
		DriverName:         driver,
		FallbackDriver:     fallback,
		FallbackDriverName: fallbackName,
		CachePVC:           cachePVC,
		Image:              image,
		Network:            network,
		ServerURL:          serverURL,
		GatewayURL:         gatewayURL,
		GatewayAdminToken:  gatewayAdmin,
		FacadeURL:          facadeURL,
		Model:              model,
		ExtraHosts:         extraHosts,
		ProxyEnv:           runtimeHostProxyEnv(),
		HTTPClient:         &http.Client{Timeout: 15 * time.Second},
		IdleTTL:            idleTTL,
		CacheDir:           cacheDir,
		CacheTTL:           cacheTTL,
	}
}

// runtimeHostCacheConfigFromEnv resolves the shared cache root and its TTL.
// An unusable root disables the mount rather than handing the engine a path
// the server cannot manage: the reaper and the mount must agree on reality.
func runtimeHostCacheConfigFromEnv() (string, time.Duration) {
	ttl := runtimeHostCacheTTLFromEnv(os.Getenv("MULTICA_RUNTIME_HOST_CACHE_TTL"))
	dir := strings.TrimSpace(os.Getenv("MULTICA_RUNTIME_HOST_CACHE_DIR"))
	if dir == "" {
		return "", ttl
	}
	if !filepath.IsAbs(dir) {
		slog.Warn("runtime host cache disabled: dir must be absolute", "dir", dir)
		return "", ttl
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		slog.Warn("runtime host cache disabled: dir not usable", "dir", dir, "error", err)
		return "", ttl
	}
	return dir, ttl
}

// runtimeHostCacheTTLFromEnv parses MULTICA_RUNTIME_HOST_CACHE_TTL with the
// same conventions as the idle TTL: Go duration, bare hours, 0/off to disable.
func runtimeHostCacheTTLFromEnv(raw string) time.Duration {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		return runtimeHostDefaultCacheTTL
	case "0", "off", "false", "disabled":
		return 0
	}
	if d, err := time.ParseDuration(v); err == nil {
		if d < 0 {
			slog.Warn("runtime host cache ttl is negative; using default", "value", raw)
			return runtimeHostDefaultCacheTTL
		}
		return d
	}
	if hours, err := strconv.ParseFloat(v, 64); err == nil {
		if hours < 0 {
			slog.Warn("runtime host cache ttl is negative; using default", "value", raw)
			return runtimeHostDefaultCacheTTL
		}
		return time.Duration(hours * float64(time.Hour))
	}
	slog.Warn("runtime host cache ttl unparsable; using default", "value", raw)
	return runtimeHostDefaultCacheTTL
}

// runtimeHostCacheBucket names the cache bucket for an image. Keying by image
// (not by user) is what makes the cache shareable: the downloaded artefacts are
// identical for every user on the same image, while the installed toolchain
// binaries stay inside each container. A different image tag gets a different
// bucket, so a CLI upgrade never reads a stale cache.
func runtimeHostCacheBucket(image string) string {
	sum := sha256.Sum256([]byte(image))
	return hex.EncodeToString(sum[:])[:16]
}

// runtimeHostIdleTTLFromEnv parses MULTICA_RUNTIME_HOST_IDLE_TTL. Accepts a Go
// duration ("168h", "30m") or a bare number read as hours ("168"). "0"/"off"
// disables reclamation. An unparsable or negative value falls back to the
// default with one warning: a typo must never silently turn resource
// reclamation off, nor reclaim hosts on a nonsense window.
func runtimeHostIdleTTLFromEnv(raw string) time.Duration {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		return runtimeHostDefaultIdleTTL
	case "0", "off", "false", "disabled":
		return 0
	}
	if d, err := time.ParseDuration(v); err == nil {
		if d < 0 {
			slog.Warn("runtime host idle ttl is negative; using default", "value", raw)
			return runtimeHostDefaultIdleTTL
		}
		return d
	}
	if hours, err := strconv.ParseFloat(v, 64); err == nil {
		if hours < 0 {
			slog.Warn("runtime host idle ttl is negative; using default", "value", raw)
			return runtimeHostDefaultIdleTTL
		}
		return time.Duration(hours * float64(time.Hour))
	}
	slog.Warn("runtime host idle ttl unparsable; using default", "value", raw)
	return runtimeHostDefaultIdleTTL
}

// EnsureHostsForUser provisions (or health-checks) the user's primary
// workspace host. Called asynchronously after SSO login: a login is explicit
// user intent, so it also revives an idle-recycled host.
// Users without a workspace yet (fresh signup, onboarding pending) are picked
// up by a later reconciler tick.
func (p *RuntimeHostProvisioner) EnsureHostsForUser(ctx context.Context, userID pgtype.UUID) error {
	return p.ensureHostsForUser(ctx, userID, true)
}

// ensureHostsForUser is the shared workspace-resolution path. reviveRecycled
// separates user intent (login, rebuild) from the background reconciler, which
// must NOT rebuild a host it just reclaimed for idleness.
func (p *RuntimeHostProvisioner) ensureHostsForUser(ctx context.Context, userID pgtype.UUID, reviveRecycled bool) error {
	workspaces, err := p.Queries.ListWorkspaces(ctx, userID)
	if err != nil {
		return fmt.Errorf("list workspaces: %w", err)
	}
	if len(workspaces) == 0 {
		return nil
	}
	return p.ensureHost(ctx, userID, workspaces[0].ID, false, reviveRecycled)
}

type runtimeHostRow struct {
	ID                 pgtype.UUID
	HostRef            pgtype.Text
	Status             string
	BootstrapExpiresAt pgtype.Timestamptz
	NextAttemptAt      pgtype.Timestamptz
	PatID              pgtype.UUID
	Driver             pgtype.Text
	DaemonID           string
	LegacyDaemonIDs    []string
}

func (p *RuntimeHostProvisioner) readHostRow(ctx context.Context, userID, workspaceID pgtype.UUID) (*runtimeHostRow, error) {
	var row runtimeHostRow
	err := p.DB.QueryRow(ctx, `
		SELECT id, host_ref, status, bootstrap_expires_at, next_attempt_at, pat_id, driver,
			COALESCE(daemon_id, ''), legacy_daemon_ids
		FROM runtime_host WHERE user_id = $1 AND workspace_id = $2`,
		userID, workspaceID).Scan(&row.ID, &row.HostRef, &row.Status, &row.BootstrapExpiresAt, &row.NextAttemptAt, &row.PatID, &row.Driver, &row.DaemonID, &row.LegacyDaemonIDs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// driverForRow keeps an existing host on the engine it was provisioned with
// (gray rollout). adoptDefault marks user intent — a forced rebuild or the
// revival of an idle-recycled host — which migrates the row to the configured
// default driver. Unknown/legacy driver values fall back to the default.
func (p *RuntimeHostProvisioner) driverForRow(row *runtimeHostRow, adoptDefault bool) (RuntimeHostDriver, string) {
	if !adoptDefault && row != nil && row.Driver.Valid && row.Driver.String != "" &&
		row.Driver.String != p.DriverName && p.FallbackDriver != nil && row.Driver.String == p.FallbackDriverName {
		return p.FallbackDriver, p.FallbackDriverName
	}
	return p.Driver, p.DriverName
}

func (p *RuntimeHostProvisioner) ensureHost(ctx context.Context, userID, workspaceID pgtype.UUID, force, reviveRecycled bool) error {
	row, err := p.readHostRow(ctx, userID, workspaceID)
	if err != nil {
		return err
	}
	adoptDefault := force || (row != nil && row.Status == runtimeHostStatusRecycled && reviveRecycled)
	driver, driverName := p.driverForRow(row, adoptDefault)
	confirmedDead := false
	if row != nil && !force {
		switch row.Status {
		case runtimeHostStatusActive:
			running, err := driver.ContainerRunning(ctx, row.HostRef.String)
			if err != nil {
				// Unknown state (engine hiccup): never tear down on a guess.
				return fmt.Errorf("inspect host container: %w", err)
			}
			if running {
				return nil
			}
			// Confirmed stopped: fall through and re-provision immediately,
			// bypassing the recent-activation guard below.
			confirmedDead = true
		case runtimeHostStatusProvisioning:
			if row.BootstrapExpiresAt.Valid && row.BootstrapExpiresAt.Time.After(time.Now()) {
				return nil // an exchange window is still open
			}
		case runtimeHostStatusFailed:
			if row.NextAttemptAt.Valid && row.NextAttemptAt.Time.After(time.Now()) {
				return nil // backing off
			}
		case runtimeHostStatusRecycled:
			// Reclaimed for idleness. Without this branch the row would fall
			// through to re-provisioning and the reconciler would rebuild the
			// container one tick after tearing it down. Only user intent
			// (SSO login, manual rebuild) brings it back.
			if !reviveRecycled {
				return nil
			}
		}
	}

	secret, err := generateRuntimeHostSecret()
	if err != nil {
		return err
	}
	name := runtimeHostName(userID, workspaceID)

	// Pin the daemon_id across recreations so UpsertAgentRuntime reuses the
	// existing agent_runtime rows (and agent.runtime_id) instead of creating
	// fresh rows on every container/Pod rebuild. Legacy per-rebuild daemon_ids
	// are recorded once so RegisterDaemon can fold them back automatically.
	daemonID, legacyDaemonIDs, err := p.resolveRuntimeHostDaemonIdentity(ctx, row, userID, workspaceID)
	if err != nil {
		return fmt.Errorf("resolve runtime host daemon id: %w", err)
	}
	// A nil Go slice encodes as SQL NULL in text[], violating the NOT NULL column.
	if legacyDaemonIDs == nil {
		legacyDaemonIDs = []string{}
	}

	// CAS upsert: win the provisioning race or skip. A concurrent provisioner
	// that already opened a fresh exchange window keeps ownership; a host
	// activated in the last 30s is left alone UNLESS this pass inspected it
	// and confirmed it dead. force (user-initiated rebuild) overrides all.
	var hostID pgtype.UUID
	err = p.DB.QueryRow(ctx, `
		INSERT INTO runtime_host (user_id, workspace_id, driver, host_ref, status, bootstrap_secret_hash, bootstrap_expires_at, daemon_id, legacy_daemon_ids)
		VALUES ($1, $2, $3, $4, 'provisioning', $5, now() + ($6::int * interval '1 second'), $9, $10::text[])
		ON CONFLICT (user_id, workspace_id) DO UPDATE SET
			driver = EXCLUDED.driver,
			host_ref = EXCLUDED.host_ref,
			status = 'provisioning',
			bootstrap_secret_hash = EXCLUDED.bootstrap_secret_hash,
			bootstrap_expires_at = EXCLUDED.bootstrap_expires_at,
			pat_id = NULL,
			next_attempt_at = NULL,
			daemon_id = CASE
				WHEN COALESCE(runtime_host.daemon_id, '') <> '' THEN runtime_host.daemon_id
				ELSE EXCLUDED.daemon_id END,
			legacy_daemon_ids = CASE
				WHEN COALESCE(runtime_host.daemon_id, '') <> '' THEN runtime_host.legacy_daemon_ids
				ELSE EXCLUDED.legacy_daemon_ids END,
			updated_at = now()
		WHERE $7::boolean
		   OR $8::boolean
		   OR (runtime_host.status <> 'provisioning'
		       AND (runtime_host.status <> 'active' OR runtime_host.updated_at <= now() - interval '30 seconds'))
		   OR (runtime_host.status = 'provisioning'
		       AND (runtime_host.bootstrap_expires_at IS NULL OR runtime_host.bootstrap_expires_at <= now()))
		RETURNING id`,
		userID, workspaceID, driverName, name, hashRuntimeHostSecret(secret),
		int(runtimeHostBootstrapTTL/time.Second), force, confirmedDead, daemonID, legacyDaemonIDs).Scan(&hostID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // another provisioner owns this host right now
	}
	if err != nil {
		return err
	}

	// Revoke the previous host PAT so a recreated host never leaves two live
	// credentials behind. Best effort: the old container is removed below.
	if row != nil && row.PatID.Valid {
		if hash, err := p.Queries.RevokePersonalAccessToken(ctx, db.RevokePersonalAccessTokenParams{
			ID:     row.PatID,
			UserID: userID,
		}); err != nil {
			slog.Warn("runtime host old PAT revoke failed", "user_id", uuidToString(userID), "error", err)
		} else if p.PATCache != nil {
			p.PATCache.Invalidate(ctx, hash)
		}
	}

	spec := RuntimeHostContainerSpec{
		Name:       name,
		Image:      p.Image,
		Network:    p.Network,
		ExtraHosts: p.ExtraHosts,
		Labels: map[string]string{
			"multica.runtime-host": "true",
			"multica.user-id":      uuidToString(userID),
			"multica.workspace-id": uuidToString(workspaceID),
		},
		Env: []string{
			"MULTICA_BOOTSTRAP_SECRET=" + secret,
			"MULTICA_SERVER_URL=" + p.ServerURL,
			"MULTICA_WORKSPACE_ID=" + uuidToString(workspaceID),
			"MULTICA_DAEMON_ID=" + daemonID,
			"MULTICA_DAEMON_DEVICE_NAME=" + name,
			"MULTICA_DAEMON_AUTO_UPDATE=false",
			"MULTICA_DAEMON_AUTO_RELOAD=false",
		},
	}
	// Propagate the backend's outbound proxy settings so tools inside the host
	// (mise/python/java/go installs, git, CLI) reach the internet through the
	// same proxy as the backend. NO_PROXY keeps srdcloud.cn and cluster svcs
	// direct. Without this, host shims try to connect directly and fail.
	spec.Env = append(spec.Env, p.ProxyEnv...)
	p.attachCacheMount(&spec)
	if err := driver.EnsureContainer(ctx, spec); err != nil {
		p.markHostFailed(ctx, hostID)
		return fmt.Errorf("ensure host container: %w", err)
	}
	slog.Info("runtime host container started",
		"user_id", uuidToString(userID), "workspace_id", uuidToString(workspaceID), "host", name,
		"daemon_id", daemonID, "legacy_daemon_ids", len(legacyDaemonIDs))
	return nil
}

// attachCacheMount binds the image's shared download-cache bucket into the
// host. Only downloads are shared: the installed toolchain binaries live in
// the container's own MISE_DATA_DIR, so two users on different versions never
// collide. A bucket that cannot be created is skipped with a warning — the
// host still provisions, it just provisions toolchains from scratch.
func (p *RuntimeHostProvisioner) attachCacheMount(spec *RuntimeHostContainerSpec) {
	if p.CachePVC != "" {
		// k8s claim mode: the driver renders this mount as the shared PVC.
		// There is no host-side bucket for the server to create or reap.
		spec.Mounts = append(spec.Mounts, RuntimeHostMount{Target: runtimeHostCacheMountTarget})
		spec.Env = append(spec.Env, "MULTICA_CACHE_DIR="+runtimeHostCacheMountTarget)
		return
	}
	if p.CacheDir == "" {
		return
	}
	bucket := filepath.Join(p.CacheDir, runtimeHostCacheBucket(p.Image))
	if err := os.MkdirAll(bucket, 0o700); err != nil {
		slog.Warn("runtime host cache bucket unavailable; provisioning without cache",
			"bucket", bucket, "error", err)
		return
	}
	spec.Mounts = append(spec.Mounts, RuntimeHostMount{Source: bucket, Target: runtimeHostCacheMountTarget})
	spec.Env = append(spec.Env, "MULTICA_CACHE_DIR="+runtimeHostCacheMountTarget)
}

func (p *RuntimeHostProvisioner) markHostFailed(ctx context.Context, hostID pgtype.UUID) {
	if _, err := p.DB.Exec(ctx, `
		UPDATE runtime_host SET status = 'failed',
			next_attempt_at = now() + ($2::int * interval '1 second'), updated_at = now()
		WHERE id = $1`, hostID, int(runtimeHostRetryBackoff/time.Second)); err != nil {
		slog.Warn("runtime host failed-mark failed", "host_id", uuidToString(hostID), "error", err)
	}
}

// RunReconciler is the background loop started from main.go: it provisions
// hosts for active bindings that missed the login hook (server restart,
// onboarding after signup), recovers confirmed-dead containers, and reclaims
// hosts that have gone task-idle beyond IdleTTL.
func (p *RuntimeHostProvisioner) RunReconciler(ctx context.Context) {
	slog.Info("runtime host reconciler started", "interval", runtimeHostReconcileTick.String())
	p.reconcileOnce(ctx)
	ticker := time.NewTicker(runtimeHostReconcileTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.reconcileOnce(ctx)
		}
	}
}

func (p *RuntimeHostProvisioner) reconcileOnce(ctx context.Context) {
	rows, err := p.DB.Query(ctx, `
		SELECT user_id FROM rdcloud_identity WHERE status = 'active'
		ORDER BY updated_at ASC LIMIT $1`, runtimeHostReconcileBatch)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("runtime host reconcile scan failed", "error", err)
		}
		return
	}
	var ids []pgtype.UUID
	for rows.Next() {
		var id pgtype.UUID
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Warn("runtime host reconcile scan failed", "error", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		// reviveRecycled=false: the reconciler must not undo its own reaping.
		if err := p.ensureHostsForUser(ctx, id, false); err != nil {
			slog.Warn("runtime host reconcile failed", "user_id", uuidToString(id), "error", err)
		}
	}
	// Reclaim after provisioning so a host recreated this pass is never
	// immediately torn down again.
	p.recycleIdleHosts(ctx)
	p.reclaimStaleCaches(ctx)
}

// reclaimStaleCaches removes toolchain download-cache buckets that no live
// container has refreshed within CacheTTL.
//
// Liveness is a stamp file, not a directory walk: the container entrypoint
// touches it at start and hourly thereafter, so a bucket in use stays young
// regardless of which image tag it belongs to. The bucket for the currently
// configured image is also stamped here, covering the window between a config
// change and the first container start. Reading one mtime per bucket keeps a
// tick O(buckets) instead of O(cached artefacts).
func (p *RuntimeHostProvisioner) reclaimStaleCaches(ctx context.Context) {
	if p.CacheDir == "" || p.CacheTTL <= 0 {
		return
	}
	entries, err := os.ReadDir(p.CacheDir)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("runtime host cache scan failed", "dir", p.CacheDir, "error", err)
		}
		return
	}
	current := runtimeHostCacheBucket(p.Image)
	now := time.Now()
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		if !entry.IsDir() {
			continue
		}
		bucket := filepath.Join(p.CacheDir, entry.Name())
		stamp := filepath.Join(bucket, runtimeHostCacheStamp)
		if entry.Name() == current {
			p.touchCacheStamp(stamp, now)
			continue
		}
		last := now
		if info, serr := os.Stat(stamp); serr == nil {
			last = info.ModTime()
		} else if info, ierr := entry.Info(); ierr == nil {
			// No stamp (a bucket created before this feature, or a container
			// that never started): fall back to the directory's own mtime.
			last = info.ModTime()
		}
		if now.Sub(last) < p.CacheTTL {
			continue
		}
		if err := os.RemoveAll(bucket); err != nil {
			slog.Warn("runtime host cache reclaim failed", "bucket", bucket, "error", err)
			continue
		}
		slog.Info("runtime host cache bucket reclaimed", "bucket", entry.Name(), "idle", now.Sub(last).String())
	}
}

// touchCacheStamp refreshes a bucket's keep-alive marker. Best effort: a failed
// stamp only makes the bucket look older, and the configured-image bucket is
// re-stamped every tick anyway.
func (p *RuntimeHostProvisioner) touchCacheStamp(stamp string, now time.Time) {
	if err := os.WriteFile(stamp, []byte(now.UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		slog.Warn("runtime host cache stamp failed", "stamp", stamp, "error", err)
	}
}

// ---------------------------------------------------------------------------
// Idle reclamation (task-idle TTL; never liveness-driven).
// ---------------------------------------------------------------------------

// runtimeHostInFlightTasks is the fail-closed in-flight guard: any status the
// terminal set does not know counts as in-flight, so a future intermediate
// state protects its host instead of silently exposing it to teardown. Mirrors
// isTerminalTaskStatus in agent_access.go.
const runtimeHostInFlightTasks = `
	SELECT EXISTS (
		SELECT 1 FROM agent_task_queue q
		JOIN agent_runtime ar ON ar.id = q.runtime_id
		WHERE ar.owner_id = $1 AND ar.workspace_id = $2
		  AND q.status NOT IN ('completed','failed','cancelled'))`

// recycleIdleHosts reclaims active hosts with no task activity for IdleTTL.
//
// The clock is last_task_at, written by task events only. A daemon heartbeats
// every ~15s whether or not it is doing work, so liveness must never feed this
// clock — otherwise "idle for 7 days" could never become true and the reaper
// would be inert.
//
// Two phases, deliberately ordered: claim flips the row to 'recycled' FIRST
// (which stops ensureHost from reviving it), then teardown removes the
// container and revokes the PAT. Removing first would leave a window where the
// row still says 'active' while the container is gone, and the reconciler's
// confirmed-dead path would rebuild it — undoing the reclamation.
func (p *RuntimeHostProvisioner) recycleIdleHosts(ctx context.Context) {
	if p.IdleTTL <= 0 {
		return
	}
	p.claimIdleHosts(ctx)
	p.teardownRecycledHosts(ctx)
}

// claimIdleHosts marks idle hosts recycled. Each candidate is probed for
// in-flight work first, and the CAS then re-checks the idle window under the
// row lock, so a task that started since the scan wins instead of being torn
// down. teardownRecycledHosts re-probes before the destructive step.
func (p *RuntimeHostProvisioner) claimIdleHosts(ctx context.Context) {
	idleSeconds := int(p.IdleTTL / time.Second)
	rows, err := p.DB.Query(ctx, `
		SELECT rh.id, rh.user_id, rh.workspace_id FROM runtime_host rh
		WHERE rh.status = 'active'
		  AND COALESCE(rh.last_task_at, rh.updated_at) < now() - ($1::int * interval '1 second')
		ORDER BY COALESCE(rh.last_task_at, rh.updated_at) ASC
		LIMIT $2`, idleSeconds, runtimeHostReconcileBatch)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("runtime host idle scan failed", "error", err)
		}
		return
	}
	type idleCandidate struct {
		ID          pgtype.UUID
		UserID      pgtype.UUID
		WorkspaceID pgtype.UUID
	}
	var candidates []idleCandidate
	for rows.Next() {
		var c idleCandidate
		if err := rows.Scan(&c.ID, &c.UserID, &c.WorkspaceID); err == nil {
			candidates = append(candidates, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Warn("runtime host idle scan failed", "error", err)
		return
	}
	for _, c := range candidates {
		if ctx.Err() != nil {
			return
		}
		var busy bool
		if err := p.DB.QueryRow(ctx, runtimeHostInFlightTasks, c.UserID, c.WorkspaceID).Scan(&busy); err != nil {
			slog.Warn("runtime host idle in-flight probe failed", "host_id", uuidToString(c.ID), "error", err)
			continue
		}
		if busy {
			continue // working: not idle, whatever the task clock says
		}
		var claimed pgtype.UUID
		err := p.DB.QueryRow(ctx, `
			UPDATE runtime_host SET
				status = 'recycled', recycled_at = now(), updated_at = now(),
				bootstrap_secret_hash = NULL, bootstrap_expires_at = NULL
			WHERE id = $1 AND status = 'active'
			  AND COALESCE(last_task_at, updated_at) < now() - ($2::int * interval '1 second')
			RETURNING id`, c.ID, idleSeconds).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // a task started, or a rebuild won the race
		}
		if err != nil {
			// A missing recycled_at column (migration 785 not applied) lands
			// here: log and skip, never disturb the provisioning path.
			slog.Warn("runtime host idle claim failed", "host_id", uuidToString(c.ID), "error", err)
			continue
		}
		slog.Info("runtime host reclaimed as idle",
			"host_id", uuidToString(c.ID), "user_id", uuidToString(c.UserID), "idle_ttl", p.IdleTTL.String())
	}
}

// teardownRecycledHosts removes reclaimed containers and retires their PAT.
// host_ref IS NOT NULL is the pending-teardown marker: it is cleared only after
// BOTH the container removal and the PAT revoke succeed, so an engine hiccup
// self-heals on a later tick instead of leaking a container. RemoveContainer is
// idempotent (404 counts as success), which makes the retry safe.
func (p *RuntimeHostProvisioner) teardownRecycledHosts(ctx context.Context) {
	rows, err := p.DB.Query(ctx, `
		SELECT id, user_id, workspace_id, host_ref, pat_id, driver FROM runtime_host
		WHERE status = 'recycled' AND host_ref IS NOT NULL
		ORDER BY updated_at ASC LIMIT $1`, runtimeHostReconcileBatch)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("runtime host teardown scan failed", "error", err)
		}
		return
	}
	type teardownRow struct {
		ID          pgtype.UUID
		UserID      pgtype.UUID
		WorkspaceID pgtype.UUID
		HostRef     pgtype.Text
		PatID       pgtype.UUID
		Driver      pgtype.Text
	}
	var pending []teardownRow
	for rows.Next() {
		var r teardownRow
		if err := rows.Scan(&r.ID, &r.UserID, &r.WorkspaceID, &r.HostRef, &r.PatID, &r.Driver); err == nil {
			pending = append(pending, r)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		slog.Warn("runtime host teardown scan failed", "error", err)
		return
	}
	for _, r := range pending {
		if ctx.Err() != nil {
			return
		}
		// Work may have arrived after the idle claim. Hand the host back
		// rather than tear down a container that is now doing something; the
		// PAT is still live at this point, so the restore is clean.
		var busy bool
		if err := p.DB.QueryRow(ctx, runtimeHostInFlightTasks, r.UserID, r.WorkspaceID).Scan(&busy); err != nil {
			slog.Warn("runtime host teardown in-flight probe failed", "host_id", uuidToString(r.ID), "error", err)
			continue
		}
		if busy {
			if _, err := p.DB.Exec(ctx, `
				UPDATE runtime_host SET status = 'active', recycled_at = NULL, updated_at = now()
				WHERE id = $1 AND status = 'recycled'`, r.ID); err != nil {
				slog.Warn("runtime host teardown restore failed", "host_id", uuidToString(r.ID), "error", err)
			}
			continue
		}
		driver, _ := p.driverForRow(&runtimeHostRow{Driver: r.Driver}, false)
		if err := driver.RemoveContainer(ctx, r.HostRef.String); err != nil {
			slog.Warn("runtime host teardown failed; will retry",
				"host_id", uuidToString(r.ID), "host", r.HostRef.String, "error", err)
			continue
		}
		if r.PatID.Valid && p.Queries != nil {
			hash, err := p.Queries.RevokePersonalAccessToken(ctx, db.RevokePersonalAccessTokenParams{
				ID:     r.PatID,
				UserID: r.UserID,
			})
			if err != nil {
				slog.Warn("runtime host teardown PAT revoke failed; will retry",
					"host_id", uuidToString(r.ID), "error", err)
				continue
			}
			if p.PATCache != nil {
				p.PATCache.Invalidate(ctx, hash)
			}
		}
		// Retire the gateway virtual key now that the container is gone and the
		// PAT revoked. Best effort: a gateway hiccup must not block teardown — the
		// key has no holder and rotates on the next bootstrap — so log and proceed
		// to finalize rather than retrying forever against an unavailable gateway.
		if p.GatewayURL != "" {
			if err := p.deregisterGatewayKey(ctx, r.UserID); err != nil {
				slog.Warn("runtime host teardown gateway deregister failed; key rotates on next bootstrap",
					"host_id", uuidToString(r.ID), "user_id", uuidToString(r.UserID), "error", err)
			}
		}
		if _, err := p.DB.Exec(ctx, `
			UPDATE runtime_host SET host_ref = NULL, pat_id = NULL, updated_at = now()
			WHERE id = $1 AND status = 'recycled'`, r.ID); err != nil {
			slog.Warn("runtime host teardown finalize failed", "host_id", uuidToString(r.ID), "error", err)
			continue
		}
		slog.Info("runtime host torn down", "host_id", uuidToString(r.ID), "user_id", uuidToString(r.UserID))
	}
}

// touchRuntimeHostTaskActivity records task activity on the owner's runtime
// host. This is the ONLY writer of last_task_at: heartbeats deliberately do not
// feed it (see recycleIdleHosts). Best-effort — a bookkeeping failure must never
// fail a task start or a terminal callback, and with the feature off it costs
// nothing. updated_at is left alone so the provisioning CAS's 30s
// recent-activation guard keeps its existing meaning.
func (h *Handler) touchRuntimeHostTaskActivity(ctx context.Context, runtimeID pgtype.UUID) {
	if h.RuntimeHosts == nil || h.DB == nil || !runtimeID.Valid {
		return
	}
	if _, err := h.DB.Exec(ctx, `
		UPDATE runtime_host rh SET last_task_at = now()
		FROM agent_runtime ar
		WHERE ar.id = $1
		  AND rh.user_id = ar.owner_id
		  AND rh.workspace_id = ar.workspace_id
		  AND rh.status = 'active'`, runtimeID); err != nil {
		slog.Warn("runtime host task activity touch failed",
			"runtime_id", uuidToString(runtimeID), "error", err)
	}
}

// registerGatewayKey upserts the user's virtual key on the credential gateway
// (idempotent per user; a rebuild rotates the key). Runs inside the bootstrap
// transaction: a gateway failure rolls the whole exchange back, leaving the
// secret unconsumed for a retry.
func (p *RuntimeHostProvisioner) registerGatewayKey(ctx context.Context, userID pgtype.UUID, virtualKey, vendorHost string) error {
	return p.registerGatewayKeyWithKind(ctx, userID, virtualKey, vendorHost, "runtime")
}

// registerGatewayKeyWithKind upserts one virtual key for (user_id, kind) on the
// credential gateway. "runtime" is the per-user host key; "external" is the
// OpenAI-compatible model API key exposed to external tools.
func (p *RuntimeHostProvisioner) registerGatewayKeyWithKind(ctx context.Context, userID pgtype.UUID, virtualKey, vendorHost, kind string) error {
	body, err := json.Marshal(map[string]string{
		"virtual_key": virtualKey,
		"user_id":     uuidToString(userID),
		"vendor_host": vendorHost,
		"kind":        kind,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.GatewayURL+"/admin/users", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", p.GatewayAdminToken)
	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("gateway admin returned %d: %s", resp.StatusCode, dockerErrorMessage(respBody))
	}
	return nil
}

// deregisterGatewayKey retires the user's virtual key on the credential gateway
// when a host is reclaimed, so the key exits with the container instead of
// lingering until the next bootstrap rotates it. Keyed by user_id: the server
// never persists the virtual key (it is handed to the host at bootstrap), and
// the gateway stores user_id UNIQUE. Idempotent — a missing user is still 200 —
// so the best-effort call is safe to repeat.
func (p *RuntimeHostProvisioner) deregisterGatewayKey(ctx context.Context, userID pgtype.UUID) error {
	return p.deregisterGatewayKeyWithKind(ctx, userID, "runtime")
}

// deregisterGatewayKeyWithKind retires only one key kind, so reclaiming a
// runtime host never revokes the user's external model API key.
func (p *RuntimeHostProvisioner) deregisterGatewayKeyWithKind(ctx context.Context, userID pgtype.UUID, kind string) error {
	body, err := json.Marshal(map[string]string{"user_id": uuidToString(userID), "kind": kind})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, p.GatewayURL+"/admin/users", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Admin-Token", p.GatewayAdminToken)
	resp, err := p.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("gateway admin delete returned %d: %s", resp.StatusCode, dockerErrorMessage(respBody))
	}
	return nil
}

func runtimeHostName(userID, workspaceID pgtype.UUID) string {
	u := uuidToString(userID)
	w := uuidToString(workspaceID)
	return "multica-host-" + u[:8] + "-" + w[:8]
}

// deterministicRuntimeHostDaemonID mints the fallback UUID for a runtime-host
// when no previous host runtime row exists to adopt. NewSHA1 (UUIDv5-style) is
// stable for a given (user, workspace) pair.
func deterministicRuntimeHostDaemonID(userID, workspaceID pgtype.UUID) string {
	seed := "multica-runtime-host:" + uuidToString(userID) + ":" + uuidToString(workspaceID)
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte(seed)).String()
}

type runtimeHostDaemonCandidate struct {
	DaemonID   string
	LastSeenAt time.Time
}

// selectRuntimeHostDaemonCandidate chooses the pinned daemon_id to adopt from
// the historical daemon_ids of one runtime-host and returns the remaining
// daemon_ids (sorted) to merge into it. The most recently seen daemon wins so
// the current online runtime rows are updated in place rather than replaced.
func selectRuntimeHostDaemonCandidate(candidates []runtimeHostDaemonCandidate) (chosen string, legacy []string) {
	latestByID := make(map[string]time.Time, len(candidates))
	for _, c := range candidates {
		id := strings.TrimSpace(c.DaemonID)
		if id == "" {
			continue
		}
		if prev, ok := latestByID[id]; !ok || c.LastSeenAt.After(prev) {
			latestByID[id] = c.LastSeenAt
		}
	}
	if len(latestByID) == 0 {
		return "", nil
	}
	ids := make([]string, 0, len(latestByID))
	for id := range latestByID {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		ti, tj := latestByID[ids[i]], latestByID[ids[j]]
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return ids[i] < ids[j]
	})
	chosen = ids[0]
	return chosen, ids[1:]
}

// resolveRuntimeHostDaemonIdentity returns the pinned daemon_id (and any
// legacy daemon_ids to merge) for a provisioning attempt.
//
// Already-pinned rows reuse runtime_host.daemon_id verbatim. On first upgrade
// (daemon_id still empty), we adopt from agent_runtime rows whose device_info
// matches THIS runtime-host's device name (os.Hostname inside a K8s pod is the
// pod name multica-host-<u8>-<w8>), strictly scoped to (workspace_id, owner_id)
// so the user's laptop/desktop daemon rows are never adopted or merged.
func (p *RuntimeHostProvisioner) resolveRuntimeHostDaemonIdentity(ctx context.Context, row *runtimeHostRow, userID, workspaceID pgtype.UUID) (string, []string, error) {
	if row != nil && strings.TrimSpace(row.DaemonID) != "" {
		return strings.TrimSpace(row.DaemonID), row.LegacyDaemonIDs, nil
	}

	hostName := runtimeHostName(userID, workspaceID)
	rows, err := p.DB.Query(ctx, `
		SELECT daemon_id, max(last_seen_at) AS last_seen_at
		FROM agent_runtime
		WHERE workspace_id = $1 AND owner_id = $2 AND daemon_id IS NOT NULL
		  AND (device_info = $3 OR device_info LIKE $4)
		GROUP BY daemon_id`,
		workspaceID, userID, hostName, hostName+" · %")
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()

	var candidates []runtimeHostDaemonCandidate
	for rows.Next() {
		var c runtimeHostDaemonCandidate
		if err := rows.Scan(&c.DaemonID, &c.LastSeenAt); err != nil {
			return "", nil, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}

	chosen, legacy := selectRuntimeHostDaemonCandidate(candidates)
	if chosen == "" {
		return deterministicRuntimeHostDaemonID(userID, workspaceID), nil, nil
	}
	return chosen, legacy, nil
}

// runtimeHostRegisteredBuiltin is one built-in runtime row just upserted by a
// daemon registration, used to fold prior runtime-host identities into it.
type runtimeHostRegisteredBuiltin struct {
	runtime  db.AgentRuntime
	provider string
}

// mergeRuntimeHostLegacyRuntimes folds the historical daemon_ids recorded on a
// runtime_host row into the newly upserted rows of that host's pinned daemon.
// It runs ONLY when:
//   - registration used a user credential (mergeOwnerID.Valid — PAT on hosts),
//     matching mergeLegacyRuntimes's MUL-8154 fence (daemon tokens never merge);
//   - runtime_host.daemon_id == req.DaemonID, i.e. this daemon IS the host's
//     pinned identity (never another machine that happens to share workspace);
//   - mergeLegacyRuntime itself re-verifies both rows are owned by mergeOwnerID
//     under FOR UPDATE row locks inside its transaction.
//
// Best-effort per merge (logged inside mergeLegacyRuntimes): a failed merge
// leaves the old row intact for the next registration to retry.
func (h *Handler) mergeRuntimeHostLegacyRuntimes(r *http.Request, _ pgtype.UUID, daemonID string, mergeOwnerID pgtype.UUID, builtins []runtimeHostRegisteredBuiltin) {
	if !mergeOwnerID.Valid || len(builtins) == 0 || h.DB == nil || h.Queries == nil || h.TxStarter == nil {
		return
	}
	ctx := r.Context()
	// Match on (user_id, daemon_id) rather than the host's provisioning workspace
	// alone: the same host daemon also registers into any secondary workspace the
	// user runs agents in, and those workspaces hold their own legacy runtime rows.
	// mergeLegacyRuntimes still scopes candidates to b.runtime.WorkspaceID and
	// mergeLegacyRuntime enforces workspace + owner equality under FOR UPDATE.
	rows, err := h.DB.Query(ctx, `
		SELECT legacy_daemon_ids
		FROM runtime_host
		WHERE user_id = $1 AND daemon_id = $2`,
		mergeOwnerID, daemonID)
	if err != nil {
		slog.Warn("runtime host legacy merge lookup failed", "daemon_id", daemonID, "error", err)
		return
	}
	defer rows.Close()

	var legacyIDs []string
	for rows.Next() {
		var ids []string
		if err := rows.Scan(&ids); err != nil {
			rows.Close()
			slog.Warn("runtime host legacy ids scan failed", "daemon_id", daemonID, "error", err)
			return
		}
		legacyIDs = append(legacyIDs, ids...)
	}
	// Close before merging so mergeLegacyRuntime can immediately acquire a
	// pool connection for its own transaction even when pool max is 1.
	rows.Close()
	if len(legacyIDs) == 0 {
		return
	}
	for _, b := range builtins {
		h.mergeLegacyRuntimes(r, b.runtime, b.provider, legacyIDs, mergeOwnerID)
	}
}

func generateRuntimeHostSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func hashRuntimeHostSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func generateVirtualKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "vk-" + hex.EncodeToString(b), nil
}

// ---------------------------------------------------------------------------
// Bootstrap exchange (public route; the one-time secret IS the credential).
// ---------------------------------------------------------------------------

type runtimeHostBootstrapRequest struct {
	Secret string `json:"secret"`
}

type runtimeHostGatewayConfig struct {
	BaseURL    string `json:"base_url"`
	VirtualKey string `json:"virtual_key"`
	Model      string `json:"model"`
	// FacadeURL is the HTTPS endpoint the vendor CLI talks to. The sandbox
	// presents its virtual key as a placeholder access token; the facade
	// resolves it to the user and signs the upstream request. No real vendor
	// credential ever enters the host.
	FacadeURL string `json:"facade_url,omitempty"`
	// RdcloudUserID is the enterprise user id the CLI requires in its
	// environment. It is an identifier, not a credential.
	RdcloudUserID string `json:"rdcloud_user_id,omitempty"`
	// VendorBaseURL is the origin the CLI must believe it talks to. The vendor
	// MCP trust predicate compares origins, so pointing the CLI at the facade
	// hostname makes it drop every vendor MCP target. Keeping the vendor origin
	// and pinning its hostname to the gateway inside the host's own network
	// namespace passes the check with zero payload rewriting.
	VendorBaseURL string `json:"vendor_base_url,omitempty"`
	VendorHost    string `json:"vendor_host,omitempty"`
	GatewayIP     string `json:"gateway_ip,omitempty"`
}

// runtimeHostFacadeURL derives the facade base from the gateway URL: same
// host, HTTPS, facade port. The host fetches the facade's CA certificate from
// the gateway's plain HTTP port at bootstrap.
func runtimeHostFacadeURL(gatewayURL string) string {
	u, err := url.Parse(gatewayURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return "https://" + net.JoinHostPort(u.Hostname(), runtimeHostFacadePort)
}

type runtimeHostBootstrapResponse struct {
	Token        string                    `json:"token"`
	PATExpiresAt string                    `json:"pat_expires_at"`
	WorkspaceID  string                    `json:"workspace_id"`
	Gateway      *runtimeHostGatewayConfig `json:"gateway,omitempty"`
}

// BootstrapRuntimeHost exchanges a one-time secret for the host credentials.
// The vendor refresh token is NEVER part of the response: the host talks to
// the credential gateway with its virtual key, and only the gateway may pull
// short-lived vendor access tokens from the internal feed.
func (h *Handler) BootstrapRuntimeHost(w http.ResponseWriter, r *http.Request) {
	if h.RuntimeHosts == nil || h.TxStarter == nil || h.Queries == nil || h.DB == nil {
		writeError(w, http.StatusNotFound, "runtime host provisioning is not enabled")
		return
	}
	var req runtimeHostBootstrapRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Secret) == "" {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	secretHash := hashRuntimeHostSecret(req.Secret)
	ctx := r.Context()

	var hostID, userID, workspaceID pgtype.UUID
	err := h.DB.QueryRow(ctx, `
		SELECT id, user_id, workspace_id FROM runtime_host
		WHERE bootstrap_secret_hash = $1 AND status = 'provisioning' AND bootstrap_expires_at > now()`,
		secretHash).Scan(&hostID, &userID, &workspaceID)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}
	if err != nil {
		slog.Warn("runtime host bootstrap lookup failed", "error", err)
		writeError(w, http.StatusInternalServerError, "bootstrap lookup failed")
		return
	}

	// A dead lineage gets no credentials: the host would register but every
	// task would fail at the gateway. Ask for a fresh srdcloud sign-in first.
	var identityStatus, rdcloudUserID string
	err = h.DB.QueryRow(ctx, `SELECT status, rdcloud_user_id FROM rdcloud_identity WHERE user_id = $1`, userID).Scan(&identityStatus, &rdcloudUserID)
	if err != nil || identityStatus != rdcloudIdentityActive {
		writeError(w, http.StatusConflict, "rdcloud binding is not active; sign in with srdcloud again")
		return
	}

	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to start transaction")
		return
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	qtx := h.Queries.WithTx(tx)

	// Re-check under the row lock: a concurrent exchange may have consumed it.
	var lockedStatus string
	err = tx.QueryRow(ctx, `
		SELECT status FROM runtime_host
		WHERE id = $1 AND bootstrap_secret_hash = $2 AND bootstrap_expires_at > now()
		FOR UPDATE`, hostID, secretHash).Scan(&lockedStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "bootstrap lock failed")
		return
	}
	if lockedStatus != runtimeHostStatusProvisioning {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}

	rawPAT, err := auth.GeneratePATToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to generate token")
		return
	}
	expiresAt := pgtype.Timestamptz{Time: time.Now().Add(runtimeHostPATValidity), Valid: true}
	pat, err := qtx.CreatePersonalAccessToken(ctx, db.CreatePersonalAccessTokenParams{
		UserID:      userID,
		Name:        runtimeHostPATName,
		TokenHash:   auth.HashToken(rawPAT),
		TokenPrefix: rawPAT[:12],
		ExpiresAt:   expiresAt,
	})
	if err != nil {
		slog.Warn("runtime host PAT mint failed", "user_id", uuidToString(userID), "error", err)
		writeError(w, http.StatusInternalServerError, "failed to create host credential")
		return
	}

	resp := runtimeHostBootstrapResponse{
		Token:        rawPAT,
		PATExpiresAt: expiresAt.Time.UTC().Format(time.RFC3339),
		WorkspaceID:  uuidToString(workspaceID),
	}
	if p := h.RuntimeHosts; p.GatewayURL != "" {
		vk, err := generateVirtualKey()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to generate gateway key")
			return
		}
		vendorBase := rdcloudProviderBaseURL()
		vendorHost := ""
		if u, perr := url.Parse(vendorBase); perr == nil {
			vendorHost = u.Hostname()
		}
		if err := p.registerGatewayKey(ctx, userID, vk, vendorHost); err != nil {
			slog.Warn("runtime host gateway registration failed", "user_id", uuidToString(userID), "error", err)
			writeError(w, http.StatusBadGateway, "credential gateway registration failed")
			return
		}
		// Resolve the gateway on the shared container network so the host can
		// pin the vendor hostname to it. Best effort: an empty value only
		// disables the transparent MCP path, never task execution.
		gatewayIP := ""
		if u, perr := url.Parse(p.GatewayURL); perr == nil && u.Hostname() != "" {
			lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if ips, lerr := net.DefaultResolver.LookupHost(lookupCtx, u.Hostname()); lerr == nil && len(ips) > 0 {
				gatewayIP = ips[0]
			}
			cancel()
		}
		resp.Gateway = &runtimeHostGatewayConfig{
			BaseURL:       p.GatewayURL + "/v1",
			VirtualKey:    vk,
			Model:         p.Model,
			FacadeURL:     p.FacadeURL,
			RdcloudUserID: rdcloudUserID,
			VendorBaseURL: vendorBase,
			VendorHost:    vendorHost,
			GatewayIP:     gatewayIP,
		}
	}

	// Consume the secret exactly once. Zero rows means a concurrent exchange
	// won the race; roll back (the PAT mint above dies with the transaction).
	tag, err := tx.Exec(ctx, `
		UPDATE runtime_host SET
			status = 'active', bootstrap_secret_hash = NULL, bootstrap_expires_at = NULL,
			pat_id = $2, updated_at = now()
		WHERE id = $1 AND status = 'provisioning' AND bootstrap_secret_hash = $3`,
		hostID, pat.ID, secretHash)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "bootstrap consume failed")
		return
	}
	if tag.RowsAffected() == 0 {
		writeError(w, http.StatusForbidden, "bootstrap secret invalid, expired or already consumed")
		return
	}
	// A newly bootstrapped container starts with an empty CLI config
	// filesystem. Reset the user-level applied_version so the first heartbeat
	// replays the saved selection (models / MCPs / custom providers) into this
	// host instead of assuming the previous container still has it.
	if _, err := tx.Exec(ctx, `
		UPDATE runtime_host_cli_config
		SET applied_version = 0, applied_at = NULL, last_error = ''
		WHERE user_id = $1`, userID); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to reset CLI config apply state")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusInternalServerError, "bootstrap commit failed")
		return
	}
	slog.Info("runtime host bootstrapped",
		"user_id", uuidToString(userID), "workspace_id", uuidToString(workspaceID), "pat_id", uuidToString(pat.ID))
	writeJSON(w, http.StatusOK, resp)
}

// ---------------------------------------------------------------------------
// Internal credential feed (credential gateway only; shared-secret auth).
// ---------------------------------------------------------------------------

// GetInternalRdcloudCredential serves the co-located credential gateway a
// short-lived vendor access token for one user. The refresh token never
// appears here. 404 when the deployment has not configured the shared secret
// (feature off), 403 on a wrong secret, 409 when the binding cannot serve.
// Audit logs carry a token fingerprint only — never the token value.
func (h *Handler) GetInternalRdcloudCredential(w http.ResponseWriter, r *http.Request) {
	shared := os.Getenv("MULTICA_GATEWAY_SHARED_SECRET")
	if shared == "" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	provided := r.Header.Get("X-Internal-Secret")
	if subtle.ConstantTimeCompare([]byte(provided), []byte(shared)) != 1 {
		writeError(w, http.StatusForbidden, "invalid internal secret")
		return
	}
	userID, ok := parseUUIDOrBadRequest(w, r.URL.Query().Get("user_id"), "user_id")
	if !ok {
		return
	}
	cred, err := h.rdcloudFreshAccessToken(r.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errRdcloudNotUsable):
			writeError(w, http.StatusConflict, "rdcloud binding is not active for this user")
		default:
			slog.Warn("internal rdcloud credential failed", "user_id", uuidToString(userID), "error", err)
			writeError(w, http.StatusInternalServerError, "failed to load rdcloud credential")
		}
		return
	}
	providerBase := rdcloudProviderBaseURL()
	if providerBase == "" {
		writeError(w, http.StatusServiceUnavailable, "rdcloud provider base url not configured")
		return
	}
	expiresAt := ""
	if cred.ExpiresAt.Valid {
		expiresAt = cred.ExpiresAt.Time.UTC().Format(time.RFC3339)
	}
	sum := sha256.Sum256([]byte(cred.AccessToken))
	slog.Info("internal rdcloud credential issued",
		"user_id", uuidToString(userID), "token_fp", hex.EncodeToString(sum[:])[:10])
	writeJSON(w, http.StatusOK, map[string]string{
		"access_token":      cred.AccessToken,
		"expires_at":        expiresAt,
		"rdcloud_user_id":   cred.RdcloudUserID,
		"client_id":         os.Getenv("RDCLOUD_CLIENT_ID"),
		"provider_base_url": providerBase,
	})
}

// GetDaemonRdcloudCredential serves the owner's runtime host a short-lived
// vendor access token at task launch (task-level credential pull). Reached
// through DaemonAuth: a PAT/JWT caller is bound to its own user id, an mdt_
// caller to the token's owner — a sandbox can only ever receive its own
// credential. The refresh token never leaves this server; the sandbox holds
// the access token only in the child process environment, never on disk.
// Audit logs carry a token fingerprint only — never the token value.
func (h *Handler) GetDaemonRdcloudCredential(w http.ResponseWriter, r *http.Request) {
	userIDStr := requestUserID(r)
	if userIDStr == "" {
		userIDStr = middleware.DaemonTokenOwnerIDFromContext(r.Context())
	}
	if userIDStr == "" {
		writeError(w, http.StatusUnauthorized, "user not authenticated")
		return
	}
	userID, ok := parseUUIDOrBadRequest(w, userIDStr, "user_id")
	if !ok {
		return
	}
	cred, err := h.rdcloudFreshAccessToken(r.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errRdcloudNotUsable):
			writeError(w, http.StatusConflict, "rdcloud binding is not active for this user")
		default:
			slog.Warn("daemon rdcloud credential failed", "user_id", uuidToString(userID), "error", err)
			writeError(w, http.StatusInternalServerError, "failed to load rdcloud credential")
		}
		return
	}
	providerBase := rdcloudProviderBaseURL()
	if providerBase == "" {
		writeError(w, http.StatusServiceUnavailable, "rdcloud provider base url not configured")
		return
	}
	expiresAt := ""
	if cred.ExpiresAt.Valid {
		expiresAt = cred.ExpiresAt.Time.UTC().Format(time.RFC3339)
	}
	sum := sha256.Sum256([]byte(cred.AccessToken))
	slog.Info("daemon rdcloud credential issued",
		"user_id", uuidToString(userID), "token_fp", hex.EncodeToString(sum[:])[:10])
	writeJSON(w, http.StatusOK, map[string]string{
		"access_token":      cred.AccessToken,
		"expires_at":        expiresAt,
		"rdcloud_user_id":   cred.RdcloudUserID,
		"provider_base_url": providerBase,
	})
}

// ---------------------------------------------------------------------------
// User-facing host status / rebuild.
// ---------------------------------------------------------------------------

// GetMyRuntimeHost reports the caller's host provisioning state. Read-only;
// container_running is a best-effort engine inspect, never a mutation.
func (h *Handler) GetMyRuntimeHost(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.DB == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false})
		return
	}
	resp := map[string]any{"enabled": true, "provisioned": false}
	var status, hostRef, workspaceID, driverName string
	var updatedAt time.Time
	err := h.DB.QueryRow(r.Context(), `
		SELECT status, host_ref, workspace_id, updated_at, driver FROM runtime_host
		WHERE user_id = $1 ORDER BY created_at ASC LIMIT 1`,
		parseUUID(userID)).Scan(&status, &hostRef, &workspaceID, &updatedAt, &driverName)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// Not provisioned yet: leave resp as-is.
	case err != nil:
		writeError(w, http.StatusInternalServerError, "failed to load runtime host")
		return
	default:
		resp["provisioned"] = true
		resp["status"] = status
		resp["host_ref"] = hostRef
		resp["workspace_id"] = workspaceID
		resp["updated_at"] = updatedAt.UTC().Format(time.RFC3339)
		resp["driver"] = driverName
		if status == runtimeHostStatusActive {
			driver, _ := h.RuntimeHosts.driverForRow(&runtimeHostRow{Driver: pgtype.Text{String: driverName, Valid: driverName != ""}}, false)
			inspectCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			running, err := driver.ContainerRunning(inspectCtx, hostRef)
			cancel()
			if err == nil {
				resp["container_running"] = running
			}
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// RebuildMyRuntimeHost force-recreates the caller's host with fresh
// credentials (revokes the old PAT, removes the container, re-provisions).
// Async: the response is 202 and the reconciler/hook completes the work.
func (h *Handler) RebuildMyRuntimeHost(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	if h.RuntimeHosts == nil || h.Queries == nil {
		writeError(w, http.StatusNotFound, "runtime host provisioning is not enabled")
		return
	}
	uid := parseUUID(userID)
	workspaces, err := h.Queries.ListWorkspaces(r.Context(), uid)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load workspaces")
		return
	}
	if len(workspaces) == 0 {
		writeError(w, http.StatusConflict, "no workspace to host a runtime in")
		return
	}
	wsID := workspaces[0].ID
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		if err := h.RuntimeHosts.ensureHost(ctx, uid, wsID, true, true); err != nil {
			slog.Warn("runtime host rebuild failed", "user_id", userID, "error", err)
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "rebuilding"})
}
