package srdcloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// 研发云 MCP gateway identifiers. Each 研发云 MCP server is reached through the
// shared Streamable HTTP endpoint with an `mcpId` header that selects it.
const (
	DefaultMCPGatewayURL = DefaultBaseURL + "/api/acbackend/streamablemcp/mcp"
	DefaultCodeHost      = "https://code.srdcloud.cn"

	MCPIDCodeRepository = 21
	MCPIDUserCenter     = 1036
)

// MCPConfig configures the 研发云 MCP client. SigningSecret is the base64
// codefree business signing secret (CODEFREE_SIGNING_SECRET); ClientID is the
// signed app id (RDCLOUD_CLIENT_ID).
type MCPConfig struct {
	URL           string
	SigningSecret string
	ClientID      string
	CodeHost      string
	Timeout       time.Duration
	HTTPClient    *http.Client
}

// MCPClient calls 研发云 MCP tools on behalf of one signed-in user, using that
// user's fresh cfToken plus the codefree HMAC request signature.
type MCPClient struct {
	url           string
	signingKey    []byte
	clientID      string
	codeHost      string
	httpClient    *http.Client
	disabledError error
}

// NewMCPClient normalizes cfg. Missing or invalid signing config produces a
// disabled client whose calls return ErrDisabled so callers can fall back.
func NewMCPClient(cfg MCPConfig) *MCPClient {
	endpoint := strings.TrimSpace(cfg.URL)
	if endpoint == "" {
		endpoint = DefaultMCPGatewayURL
	}
	codeHost := strings.TrimRight(strings.TrimSpace(cfg.CodeHost), "/")
	if codeHost == "" {
		codeHost = DefaultCodeHost
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	httpClient := &http.Client{Timeout: timeout}
	if cfg.HTTPClient != nil {
		clone := *cfg.HTTPClient
		httpClient = &clone
	}
	c := &MCPClient{
		url:        endpoint,
		clientID:   strings.TrimSpace(cfg.ClientID),
		codeHost:   codeHost,
		httpClient: httpClient,
	}
	secret := strings.TrimSpace(cfg.SigningSecret)
	if secret == "" || c.clientID == "" {
		c.disabledError = ErrDisabled
		return c
	}
	key, err := base64.StdEncoding.DecodeString(secret)
	if err != nil || len(key) == 0 {
		c.disabledError = fmt.Errorf("%w: invalid CODEFREE_SIGNING_SECRET", ErrDisabled)
		return c
	}
	c.signingKey = key
	return c
}

// MCPFromEnv builds the MCP client from RDCLOUD_MCP_API_URL (optional),
// CODEFREE_SIGNING_SECRET, RDCLOUD_CLIENT_ID and SRDCLOUD_CODE_HOST (optional).
// When the MCP URL is not set it is derived from the configured 研发云 OAuth
// origin, falling back to the production gateway.
func MCPFromEnv() *MCPClient {
	endpoint := strings.TrimSpace(os.Getenv("RDCLOUD_MCP_API_URL"))
	if endpoint == "" {
		endpoint = mcpGatewayURLFromEnv()
	}
	return NewMCPClient(MCPConfig{
		URL:           endpoint,
		SigningSecret: os.Getenv("CODEFREE_SIGNING_SECRET"),
		ClientID:      os.Getenv("RDCLOUD_CLIENT_ID"),
		CodeHost:      os.Getenv("SRDCLOUD_CODE_HOST"),
	})
}

func mcpGatewayURLFromEnv() string {
	for _, key := range []string{"RDCLOUD_REFRESH_URL", "RDCLOUD_TOKEN_URL", "RDCLOUD_AUTH_URL"} {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		return u.Scheme + "://" + u.Host + "/api/acbackend/streamablemcp/mcp"
	}
	return DefaultMCPGatewayURL
}

// Enabled reports whether the client has a usable endpoint and signing config.
func (c *MCPClient) Enabled() bool {
	return c != nil && c.disabledError == nil && len(c.signingKey) > 0 && c.clientID != ""
}

// CodeHost returns the code-host origin used to build clone URLs.
func (c *MCPClient) CodeHost() string {
	if c == nil {
		return ""
	}
	return c.codeHost
}

// RepoCloneURL derives the HTTPS clone URL for a repository from the code
// host and its full name, matching the capability-open Repository.CloneURL.
func (c *MCPClient) RepoCloneURL(fullName string) string {
	base := strings.TrimRight(strings.TrimSpace(c.CodeHost()), "/")
	full := strings.Trim(strings.TrimSpace(fullName), "/")
	if base == "" || full == "" {
		return ""
	}
	return base + "/" + full + ".git"
}

// MCPProject is one project returned by 用户中心.list_projects.
type MCPProject struct {
	ProjectID          string `json:"projectId"`
	ProjectName        string `json:"projectName"`
	ProjectDisplayName string `json:"projectDisplayName"`
	CompanyName        string `json:"companyName"`
}

// MCPRepository is one repository returned by 代码库.repository_list.
type MCPRepository struct {
	ID          int64  `json:"repoId"`
	DisplayName string `json:"repositoryDisplayName"`
	Name        string `json:"repositoryName"`
	FullName    string `json:"repoFullName"`
}

// MCPRepositoryPage is one page of repository_list results.
type MCPRepositoryPage struct {
	Items     []MCPRepository
	Total     int
	Page      int
	PageCount int
}

// ListMCPProjects lists the signed-in user's projects via the 用户中心 MCP.
func (c *MCPClient) ListMCPProjects(ctx context.Context, token, userID string) ([]MCPProject, error) {
	data, err := c.callTool(ctx, token, userID, MCPIDUserCenter, "list_projects", map[string]any{})
	if err != nil {
		return nil, err
	}
	var payload struct {
		Projects []MCPProject `json:"projects"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("srdcloud mcp: decode list_projects: %w", err)
	}
	return payload.Projects, nil
}

// ListMCPRepositories lists repositories of a project through the 代码库 MCP.
// The parent project selector aggregates all sub-project repositories in one
// upstream call via isParentProj=1, so no client-side project tree sweep is
// needed.
func (c *MCPClient) ListMCPRepositories(ctx context.Context, token, userID, projName string, page, pageSize int, search string) (MCPRepositoryPage, error) {
	projName = strings.TrimSpace(projName)
	if projName == "" {
		return MCPRepositoryPage{}, fmt.Errorf("srdcloud mcp: project name is required")
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	args := map[string]any{
		"projName":     projName,
		"isParentProj": 1,
		"pageNum":      page,
		"pageSize":     pageSize,
	}
	if s := strings.TrimSpace(search); s != "" {
		args["repositoryName"] = s
	}
	data, err := c.callTool(ctx, token, userID, MCPIDCodeRepository, "repository_list", args)
	if err != nil {
		return MCPRepositoryPage{}, err
	}
	var payload struct {
		DataList  []MCPRepository `json:"dataList"`
		DataCount int             `json:"dataCount"`
		PageNum   int             `json:"pageNum"`
		PageCount int             `json:"pageCount"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return MCPRepositoryPage{}, fmt.Errorf("srdcloud mcp: decode repository_list: %w", err)
	}
	pageNum := payload.PageNum
	if pageNum == 0 {
		pageNum = page
	}
	pageCount := payload.PageCount
	if pageCount == 0 && payload.DataCount > 0 {
		pageCount = (payload.DataCount + pageSize - 1) / pageSize
	}
	return MCPRepositoryPage{
		Items:     payload.DataList,
		Total:     payload.DataCount,
		Page:      pageNum,
		PageCount: pageCount,
	}, nil
}

func mcpNonce() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return hex.EncodeToString(buf[:])
	}
	return strconv.FormatInt(time.Now().UnixNano(), 16)
}

// mcpSignatureHeaders builds the codefree HMAC request signature:
// HMAC-SHA256(base64decode(secret), METHOD\nclient_id\ntimestamp\nnonce).
func (c *MCPClient) mcpSignatureHeaders(method string, now time.Time) map[string]string {
	ts := strconv.FormatInt(now.Unix(), 10)
	nonce := mcpNonce()
	msg := strings.Join([]string{strings.ToUpper(method), c.clientID, ts, nonce}, "\n")
	mac := hmac.New(sha256.New, c.signingKey)
	_, _ = mac.Write([]byte(msg))
	return map[string]string{
		"X-Cf-AppId":     c.clientID,
		"X-Cf-Timestamp": ts,
		"X-Cf-Nonce":     nonce,
		"X-Cf-Signature": base64.StdEncoding.EncodeToString(mac.Sum(nil)),
	}
}

func (c *MCPClient) callTool(ctx context.Context, token, userID string, mcpID int, tool string, args map[string]any) (json.RawMessage, error) {
	if !c.Enabled() {
		if c != nil && c.disabledError != nil {
			return nil, c.disabledError
		}
		return nil, ErrDisabled
	}
	token = strings.TrimSpace(token)
	userID = strings.TrimSpace(userID)
	if token == "" || userID == "" {
		return nil, fmt.Errorf("srdcloud mcp: user token and id are required")
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": args,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("srdcloud mcp: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("srdcloud mcp: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Cf-Token", token)
	req.Header.Set("userId", userID)
	req.Header.Set("projectId", "0")
	req.Header.Set("clientType", "codefree-o")
	req.Header.Set("mcpId", strconv.Itoa(mcpID))
	for k, v := range c.mcpSignatureHeaders(http.MethodPost, time.Now()) {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("srdcloud mcp: request %s: %w", tool, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodySize))
	if err != nil {
		return nil, fmt.Errorf("srdcloud mcp: read response: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, &APIError{Status: resp.StatusCode, Message: mcpGatewayError(raw)}
	}
	rpc, err := parseMCPToolResponse(resp.Header.Get("Content-Type"), raw, 1)
	if err != nil {
		return nil, err
	}
	if rpc.Error != nil {
		return nil, &APIError{Status: http.StatusOK, Code: strconv.Itoa(rpc.Error.Code), Message: rpc.Error.Message}
	}
	if rpc.Result == nil {
		return nil, errors.New("srdcloud mcp: empty tool response")
	}
	text := mcpContentText(rpc.Result.Content)
	if strings.TrimSpace(text) == "" {
		if rpc.Result.IsError {
			return nil, &APIError{Status: http.StatusOK, Message: "研发云 MCP 工具调用失败"}
		}
		return json.RawMessage("{}"), nil
	}
	if rpc.Result.IsError {
		return nil, &APIError{Status: http.StatusOK, Message: mcpToolErrorMessage(text)}
	}
	var envelope struct {
		Code json.RawMessage `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &envelope); err != nil {
		// A tool may return plain text on success; hand it back as-is.
		return json.RawMessage(text), nil
	}
	s := strings.Trim(strings.TrimSpace(string(envelope.Code)), `"`)
	if s != "" && s != "null" && s != "0" && s != "200" && s != "success" && s != "ok" {
		msg := strings.TrimSpace(envelope.Msg)
		if msg == "" {
			msg = "研发云 MCP 调用失败"
		}
		return nil, &APIError{Status: http.StatusOK, Code: s, Message: msg}
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		// Some tools (e.g. 用户中心 list_projects) return the payload directly
		// without a {code,data} envelope.
		if s == "" && strings.TrimSpace(envelope.Msg) == "" {
			return json.RawMessage(text), nil
		}
		return json.RawMessage("{}"), nil
	}
	return envelope.Data, nil
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpRPCResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError"`
}

type mcpRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id"`
	Result  *mcpRPCResult `json:"result"`
	Error   *mcpRPCError  `json:"error"`
}

func mcpContentText(items []mcpContent) string {
	var builder strings.Builder
	for _, item := range items {
		if item.Type != "" && item.Type != "text" {
			continue
		}
		builder.WriteString(item.Text)
	}
	return builder.String()
}

// parseMCPToolResponse accepts either a plain JSON-RPC body or a Streamable
// HTTP SSE stream and returns the response matching wantID.
func parseMCPToolResponse(contentType string, raw []byte, wantID int) (mcpRPCResponse, error) {
	trimmed := bytes.TrimSpace(raw)
	isSSE := strings.Contains(strings.ToLower(contentType), "text/event-stream") ||
		bytes.HasPrefix(trimmed, []byte("event:")) ||
		bytes.Contains(raw, []byte("\ndata:"))
	if !isSSE {
		var msg mcpRPCResponse
		if err := json.Unmarshal(trimmed, &msg); err != nil {
			return mcpRPCResponse{}, fmt.Errorf("srdcloud mcp: decode response: %w", err)
		}
		return msg, nil
	}

	var (
		fallback  *mcpRPCResponse
		dataLines []string
	)
	tryEvent := func() *mcpRPCResponse {
		if len(dataLines) == 0 {
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var msg mcpRPCResponse
		if err := json.Unmarshal([]byte(payload), &msg); err != nil {
			return nil
		}
		if msg.Result == nil && msg.Error == nil {
			return nil
		}
		return &msg
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			if msg := tryEvent(); msg != nil {
				if id, ok := msg.ID.(float64); ok && int(id) == wantID {
					return *msg, nil
				}
				if fallback == nil {
					fallback = msg
				}
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if msg := tryEvent(); msg != nil {
		if id, ok := msg.ID.(float64); ok && int(id) == wantID {
			return *msg, nil
		}
		if fallback == nil {
			fallback = msg
		}
	}
	if fallback != nil {
		return *fallback, nil
	}
	return mcpRPCResponse{}, errors.New("srdcloud mcp: empty event stream response")
}

func mcpGatewayError(raw []byte) string {
	var body struct {
		Status  int    `json:"Status"`
		Detail  string `json:"Detail"`
		Message string `json:"message"`
		Msg     string `json:"msg"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err == nil {
		for _, candidate := range []string{body.Detail, body.Message, body.Msg, body.Error} {
			if strings.TrimSpace(candidate) != "" {
				return candidate
			}
		}
		if body.Status != 0 {
			return fmt.Sprintf("status %d", body.Status)
		}
	}
	text := strings.TrimSpace(string(raw))
	if len(text) > 300 {
		text = text[:300]
	}
	return text
}

func mcpToolErrorMessage(text string) string {
	var body struct {
		Msg     string `json:"msg"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &body); err == nil {
		for _, candidate := range []string{body.Msg, body.Message, body.Error} {
			if strings.TrimSpace(candidate) != "" {
				return candidate
			}
		}
	}
	text = strings.TrimSpace(text)
	if len(text) > 300 {
		text = text[:300]
	}
	if text == "" {
		return "研发云 MCP 工具调用失败"
	}
	return text
}
