package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeK8sAPIServer emulates the subset of the Kubernetes API server the
// K8sDriver touches: POST/GET/DELETE on namespaced pods. It records every
// request and serves a scripted phase sequence so tests can drive the
// scheduling wait without a real cluster.
type fakeK8sAPIServer struct {
	mu       sync.Mutex
	pods     map[string]map[string]any
	phases   map[string][]string // name -> phase script, served in order
	calls    []string            // "METHOD path" audit trail
	authFail bool
}

func newFakeK8sAPIServer() *fakeK8sAPIServer {
	return &fakeK8sAPIServer{pods: map[string]map[string]any{}, phases: map[string][]string{}}
}

func (s *fakeK8sAPIServer) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.calls = append(s.calls, r.Method+" "+r.URL.RequestURI())
	s.mu.Unlock()

	if s.authFail && r.Header.Get("Authorization") == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]

	switch r.Method {
	case http.MethodPost:
		if !strings.HasSuffix(r.URL.Path, "/pods") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var pod map[string]any
		if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		meta := pod["metadata"].(map[string]any)
		podName := meta["name"].(string)
		s.mu.Lock()
		s.pods[podName] = pod
		// Keep a pre-scripted phase sequence (tests drive failure paths by
		// seeding phases before the create); only default when unscripted.
		if _, ok := s.phases[podName]; !ok {
			s.phases[podName] = []string{"Pending", "Pending", "Running"}
		}
		s.mu.Unlock()
		meta["namespace"] = "multica"
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(pod)

	case http.MethodGet:
		s.mu.Lock()
		pod, ok := s.pods[name]
		script := s.phases[name]
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		phase := "Running"
		if n := len(script); n > 0 {
			phase = script[0]
			// The last scripted phase repeats forever: a stuck-Pending pod
			// must stay Pending so the scheduling wait can time out.
			if n > 1 {
				s.mu.Lock()
				s.phases[name] = script[1:]
				s.mu.Unlock()
			}
		}
		if _, ok := pod["status"]; !ok {
			pod["status"] = map[string]any{}
		}
		pod["status"].(map[string]any)["phase"] = phase
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pod)

	case http.MethodDelete:
		s.mu.Lock()
		_, ok := s.pods[name]
		delete(s.pods, name)
		s.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}

func testK8sDriver(t *testing.T, srv *httptest.Server) *K8sDriver {
	t.Helper()
	d := NewK8sDriver(srv.URL, "test-token", "multica")
	d.waitTimeout = 3 * time.Second
	return d
}

func TestK8sDriverEnsureContainer(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)

	spec := RuntimeHostContainerSpec{
		Name:    "multica-host-deadbeef-cafebabe",
		Image:   "192.168.28.173:9949/multica/runtime-host:m1-l3",
		Network: "multica-runtime-net",
		Labels:  map[string]string{"multica.runtime-host": "true", "multica.user-id": "deadbeef"},
		Env:     []string{"MULTICA_BOOTSTRAP_SECRET=abc", "MULTICA_SERVER_URL=http://backend:30808"},
		Mounts:  []RuntimeHostMount{{Source: "/var/lib/multica/runtime-cache/bucket", Target: "/multica-cache"}},
	}
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatalf("EnsureContainer: %v", err)
	}

	api.mu.Lock()
	pod, ok := api.pods[spec.Name]
	calls := append([]string(nil), api.calls...)
	api.mu.Unlock()
	if !ok {
		t.Fatalf("pod not recorded; calls=%v", calls)
	}
	if calls[0] != "DELETE /api/v1/namespaces/multica/pods/multica-host-deadbeef-cafebabe?propagation=Background" {
		t.Errorf("first call should be a delete of the stale pod, got %q", calls[0])
	}
	meta := pod["metadata"].(map[string]any)
	if meta["name"] != spec.Name {
		t.Errorf("metadata.name = %v", meta["name"])
	}
	if meta["namespace"] != "multica" {
		t.Errorf("metadata.namespace = %v", meta["namespace"])
	}
	mlabels := meta["labels"].(map[string]any)
	if mlabels["multica.user-id"] != "deadbeef" {
		t.Errorf("labels lost: %v", mlabels)
	}
	container := pod["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	if container["image"] != spec.Image {
		t.Errorf("image = %v", container["image"])
	}
	if container["name"] != "runtime-host" {
		t.Errorf("container name = %v", container["name"])
	}
	env := container["env"].([]any)
	if len(env) != 2 {
		t.Fatalf("env len = %d", len(env))
	}
	if env[0].(map[string]any)["name"] != "MULTICA_BOOTSTRAP_SECRET" || env[0].(map[string]any)["value"] != "abc" {
		t.Errorf("env[0] = %v", env[0])
	}
	volumes := pod["spec"].(map[string]any)["volumes"].([]any)
	if len(volumes) != 1 {
		t.Fatalf("volumes = %v", volumes)
	}
	if volumes[0].(map[string]any)["name"] != "mount-multica-cache" {
		t.Errorf("volume name = %v", volumes[0])
	}
	mounts := container["volumeMounts"].([]any)
	if mounts[0].(map[string]any)["mountPath"] != "/multica-cache" {
		t.Errorf("mountPath = %v", mounts[0])
	}
	if pod["spec"].(map[string]any)["restartPolicy"] != "Never" {
		t.Errorf("restartPolicy = %v", pod["spec"].(map[string]any)["restartPolicy"])
	}

	running, err := d.ContainerRunning(context.Background(), spec.Name)
	if err != nil || !running {
		t.Errorf("ContainerRunning after ensure: running=%v err=%v", running, err)
	}
	if err := d.RemoveContainer(context.Background(), spec.Name); err != nil {
		t.Fatalf("RemoveContainer: %v", err)
	}
	if err := d.RemoveContainer(context.Background(), spec.Name); err != nil {
		t.Errorf("RemoveContainer not idempotent: %v", err)
	}
}

func TestK8sDriverContainerRunningPhases(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)

	spec := RuntimeHostContainerSpec{Name: "multica-host-aaaa-bbbb", Image: "img:1"}
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatalf("EnsureContainer: %v", err)
	}

	running, err := d.ContainerRunning(context.Background(), spec.Name)
	if err != nil || !running {
		t.Errorf("Running phase should report running=true: %v %v", running, err)
	}

	// Absent pod: false with nil error.
	api.mu.Lock()
	delete(api.pods, spec.Name)
	api.mu.Unlock()
	running, err = d.ContainerRunning(context.Background(), spec.Name)
	if err != nil || running {
		t.Errorf("absent pod should report running=false err=nil: %v %v", running, err)
	}
}

func TestK8sDriverEnsureContainerTerminalPhase(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)

	spec := RuntimeHostContainerSpec{Name: "multica-host-cccc-dddd", Image: "img:1"}
	api.mu.Lock()
	api.phases[spec.Name] = []string{"Pending", "Failed"}
	api.mu.Unlock()

	if err := d.EnsureContainer(context.Background(), spec); err == nil {
		t.Fatal("EnsureContainer should fail when the pod reaches a terminal phase")
	}
}

func TestK8sDriverEnsureContainerScheduleTimeout(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := NewK8sDriver(srv.URL, "test-token", "multica")
	d.waitTimeout = 1500 * time.Millisecond

	api.mu.Lock()
	api.phases["multica-host-eeee-ffff"] = []string{"Pending"}
	api.mu.Unlock()

	spec := RuntimeHostContainerSpec{Name: "multica-host-eeee-ffff", Image: "img:1"}
	if err := d.EnsureContainer(context.Background(), spec); err == nil {
		t.Fatal("EnsureContainer should fail when the pod never leaves Pending")
	}
}

func TestK8sDriverUnauthorized(t *testing.T) {
	api := newFakeK8sAPIServer()
	api.authFail = true
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := NewK8sDriver(srv.URL, "", "multica") // no token → unauthenticated request

	_, err := d.ContainerRunning(context.Background(), "multica-host-1111-2222")
	if err == nil {
		t.Fatal("unauthenticated request should surface as an error, not silent success")
	}
}

func TestK8sDriverHostAliases(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)

	spec := RuntimeHostContainerSpec{
		Name:  "multica-host-1111-aaaa",
		Image: "img:1",
		ExtraHosts: []string{
			"vendor.example:10.0.0.5", "mirror.example:10.0.0.5",
			"bad-entry", "solo.example:10.0.0.9", ":10.0.0.9", "noip:",
		},
	}
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatalf("EnsureContainer: %v", err)
	}
	api.mu.Lock()
	pod := api.pods[spec.Name]
	api.mu.Unlock()
	aliases, ok := pod["spec"].(map[string]any)["hostAliases"].([]any)
	if !ok || len(aliases) != 2 {
		t.Fatalf("hostAliases should group valid entries by IP, got %v", pod["spec"].(map[string]any)["hostAliases"])
	}
	first := aliases[0].(map[string]any)
	if first["ip"] != "10.0.0.5" || len(first["hostnames"].([]any)) != 2 {
		t.Errorf("first alias = %v, want ip 10.0.0.5 with 2 hostnames", first)
	}
	second := aliases[1].(map[string]any)
	if second["ip"] != "10.0.0.9" || len(second["hostnames"].([]any)) != 1 {
		t.Errorf("second alias = %v, want ip 10.0.0.9 with 1 hostname", second)
	}
}

func TestK8sDriverNodeSelector(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)
	d.NodeSelector = k8sNodeSelector("kubernetes.io/hostname=k8s-master, bad-entry, zone=dev")

	spec := RuntimeHostContainerSpec{Name: "multica-host-3333-cccc", Image: "img:1"}
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatalf("EnsureContainer: %v", err)
	}
	api.mu.Lock()
	pod := api.pods[spec.Name]
	api.mu.Unlock()
	sel, ok := pod["spec"].(map[string]any)["nodeSelector"].(map[string]any)
	if !ok || sel["kubernetes.io/hostname"] != "k8s-master" || sel["zone"] != "dev" || len(sel) != 2 {
		t.Fatalf("nodeSelector = %v, want hostname+zone only", pod["spec"].(map[string]any)["nodeSelector"])
	}
}

func TestK8sNodeSelectorParsing(t *testing.T) {
	if got := k8sNodeSelector(""); got != nil {
		t.Errorf("empty raw should yield nil, got %v", got)
	}
	if got := k8sNodeSelector("bad-entry,=v,k="); got != nil {
		t.Errorf("all-malformed raw should yield nil, got %v", got)
	}
	got := k8sNodeSelector(" a = b ,, c=d ")
	if len(got) != 2 || got["a"] != "b" || got["c"] != "d" {
		t.Errorf("parsed = %v", got)
	}
}

func TestK8sDriverResourcesAndSpread(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)
	d.Resources = &k8sResourceRequirements{
		Requests: map[string]string{"cpu": "100m", "memory": "256Mi"},
		Limits:   map[string]string{"memory": "2Gi"},
	}
	d.SpreadHosts = true

	spec := RuntimeHostContainerSpec{Name: "multica-host-5555-eeee", Image: "img:1"}
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatalf("EnsureContainer: %v", err)
	}
	api.mu.Lock()
	pod := api.pods[spec.Name]
	api.mu.Unlock()

	container := pod["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	res, ok := container["resources"].(map[string]any)
	if !ok {
		t.Fatalf("container.resources missing: %v", container)
	}
	req := res["requests"].(map[string]any)
	if req["cpu"] != "100m" || req["memory"] != "256Mi" {
		t.Errorf("requests = %v, want cpu=100m memory=256Mi", req)
	}
	lim := res["limits"].(map[string]any)
	if lim["memory"] != "2Gi" || len(lim) != 1 {
		t.Errorf("limits = %v, want memory=2Gi only", lim)
	}

	constraints, ok := pod["spec"].(map[string]any)["topologySpreadConstraints"].([]any)
	if !ok || len(constraints) != 1 {
		t.Fatalf("topologySpreadConstraints = %v, want 1 entry", pod["spec"].(map[string]any)["topologySpreadConstraints"])
	}
	c := constraints[0].(map[string]any)
	if c["maxSkew"].(float64) != 1 || c["topologyKey"] != "kubernetes.io/hostname" || c["whenUnsatisfiable"] != "ScheduleAnyway" {
		t.Errorf("constraint = %v", c)
	}
	sel := c["labelSelector"].(map[string]any)["matchLabels"].(map[string]any)
	if sel["multica.runtime-host"] != "true" {
		t.Errorf("spread labelSelector = %v", sel)
	}
	labels := pod["metadata"].(map[string]any)["labels"].(map[string]any)
	if labels["multica.runtime-host"] != "true" {
		t.Errorf("spread label should be ensured on the pod, labels = %v", labels)
	}
}

func TestK8sDriverSchedulingOmittedWhenDisabled(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)

	spec := RuntimeHostContainerSpec{Name: "multica-host-6666-ffff", Image: "img:1"}
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatalf("EnsureContainer: %v", err)
	}
	api.mu.Lock()
	pod := api.pods[spec.Name]
	api.mu.Unlock()
	podSpec := pod["spec"].(map[string]any)
	if _, ok := podSpec["topologySpreadConstraints"]; ok {
		t.Errorf("spread constraint should be omitted when SpreadHosts is off: %v", podSpec["topologySpreadConstraints"])
	}
	container := podSpec["containers"].([]any)[0].(map[string]any)
	if _, ok := container["resources"]; ok {
		t.Errorf("resources should be omitted when nil: %v", container["resources"])
	}
}

func TestK8sRuntimeHostResourcesFromEnv(t *testing.T) {
	for _, k := range []string{
		"MULTICA_RUNTIME_HOST_K8S_CPU_REQUEST", "MULTICA_RUNTIME_HOST_K8S_CPU_LIMIT",
		"MULTICA_RUNTIME_HOST_K8S_MEMORY_REQUEST", "MULTICA_RUNTIME_HOST_K8S_MEMORY_LIMIT",
	} {
		t.Setenv(k, "")
	}
	got := k8sRuntimeHostResourcesFromEnv()
	if got.Requests["cpu"] != "100m" || got.Requests["memory"] != "256Mi" {
		t.Errorf("default requests = %v, want cpu=100m memory=256Mi", got.Requests)
	}
	if got.Limits != nil {
		t.Errorf("default limits should be unset, got %v", got.Limits)
	}

	t.Setenv("MULTICA_RUNTIME_HOST_K8S_CPU_REQUEST", "250m")
	t.Setenv("MULTICA_RUNTIME_HOST_K8S_MEMORY_REQUEST", "1Gi")
	t.Setenv("MULTICA_RUNTIME_HOST_K8S_CPU_LIMIT", "2")
	t.Setenv("MULTICA_RUNTIME_HOST_K8S_MEMORY_LIMIT", "4Gi")
	got = k8sRuntimeHostResourcesFromEnv()
	if got.Requests["cpu"] != "250m" || got.Requests["memory"] != "1Gi" {
		t.Errorf("overridden requests = %v", got.Requests)
	}
	if got.Limits["cpu"] != "2" || got.Limits["memory"] != "4Gi" {
		t.Errorf("overridden limits = %v", got.Limits)
	}
}

func TestRuntimeHostK8sSpreadFromEnv(t *testing.T) {
	cases := map[string]bool{
		"": true, "on": true, "1": true, "true": true,
		"0": false, "off": false, "OFF": false, "false": false, "disabled": false,
	}
	for raw, want := range cases {
		if got := runtimeHostK8sSpreadFromEnv(raw); got != want {
			t.Errorf("runtimeHostK8sSpreadFromEnv(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestK8sDriverCachePVC(t *testing.T) {
	api := newFakeK8sAPIServer()
	srv := httptest.NewServer(http.HandlerFunc(api.handler))
	defer srv.Close()
	d := testK8sDriver(t, srv)
	d.CachePVC = "multica-runtime-cache"

	spec := RuntimeHostContainerSpec{
		Name:  "multica-host-2222-bbbb",
		Image: "img:1",
		Mounts: []RuntimeHostMount{
			{Target: "/multica-cache"},
			{Source: "/srv/other", Target: "/other"},
		},
	}
	if err := d.EnsureContainer(context.Background(), spec); err != nil {
		t.Fatalf("EnsureContainer: %v", err)
	}
	api.mu.Lock()
	pod := api.pods[spec.Name]
	api.mu.Unlock()
	volumes := pod["spec"].(map[string]any)["volumes"].([]any)
	if len(volumes) != 2 {
		t.Fatalf("volumes = %v, want 2", volumes)
	}
	cache := volumes[0].(map[string]any)
	pvc, ok := cache["persistentVolumeClaim"].(map[string]any)
	if !ok || pvc["claimName"] != "multica-runtime-cache" {
		t.Errorf("cache mount should use the PVC, got %v", cache)
	}
	if _, hasEmpty := cache["emptyDir"]; hasEmpty {
		t.Errorf("cache mount must not be emptyDir when CachePVC is set: %v", cache)
	}
	other := volumes[1].(map[string]any)
	if _, ok := other["emptyDir"]; !ok {
		t.Errorf("non-cache mount should stay emptyDir, got %v", other)
	}
}

func TestRuntimeHostProxyEnv(t *testing.T) {
	// Clear any ambient proxy vars, then set the two standard ones plus NO_PROXY.
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		t.Setenv(k, "")
	}
	t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	t.Setenv("NO_PROXY", "localhost,.srdcloud.cn,192.168.0.0/16")

	got := make(map[string]string)
	for _, e := range runtimeHostProxyEnv() {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", e)
		}
		got[k] = v
	}
	if got["HTTP_PROXY"] != "http://proxy.example:3128" ||
		got["HTTPS_PROXY"] != "http://proxy.example:3128" ||
		got["NO_PROXY"] != "localhost,.srdcloud.cn,192.168.0.0/16" {
		t.Fatalf("proxy env = %v", got)
	}
	if len(got) != 3 {
		t.Fatalf("unexpected extra proxy vars: %v", got)
	}
}
