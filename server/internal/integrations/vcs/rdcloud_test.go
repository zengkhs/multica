package vcs

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/srdcloud"
)

// The shared VCS handler looks up diff stats for providers whose webhook
// payload carries no line counts. 研发云 serves them through the
// capability-open API, so the rdcloud provider must implement the fetcher.
var _ PullRequestStatsFetcher = rdcloudProvider{}

// The webhook handler checks repository access through this interface when a
// provider opts in; 研发云 answers it with the capability-open repoDetail API.
var _ RepositoryAccessChecker = rdcloudProvider{}

func withRdcloudOpenAPI(t *testing.T, client *srdcloud.Client) {
	t.Helper()
	prev := rdcloudOpenAPI
	rdcloudOpenAPI = func() *srdcloud.Client { return client }
	t.Cleanup(func() { rdcloudOpenAPI = prev })
}

func TestRdcloudPullRequestStats(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/codebackend/codeoutward/srdcode/v2/repoDetail":
			_, _ = io.WriteString(w, `{"code":"200","data":{"id":477819,"repoFullName":"zzzhhw/iotc"}}`)
		case "/api/codebackend/codeoutward/srdcode/v2/mergeRequest/fileChanges":
			_, _ = io.WriteString(w, `{"code":"200","data":{"dataCount":2,"dataList":[
				{"fileName":"a.go","diffType":"E","addLines":12,"delLines":3},
				{"fileName":"b.go","diffType":"A","addLines":8,"delLines":0}
			]}}`)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"}))

	stats, err := rdcloudProvider{}.PullRequestStats(context.Background(), "https://code.srdcloud.cn", "zzzhhw", "iotc", 42, "sso-token")
	if err != nil {
		t.Fatalf("PullRequestStats: %v", err)
	}
	if stats.Additions != 20 || stats.Deletions != 3 || stats.ChangedFiles != 2 {
		t.Errorf("stats = %+v, want 20/3/2", stats)
	}
}

func TestRdcloudPullRequestStatsRequiresOpenAPI(t *testing.T) {
	withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{}))
	if _, err := (rdcloudProvider{}).PullRequestStats(context.Background(), "https://code.srdcloud.cn", "zzzhhw", "iotc", 42, "tok"); err == nil {
		t.Fatal("expected error when capability-open client is not configured")
	}
	if _, err := (rdcloudProvider{}).PullRequestStats(context.Background(), "https://code.srdcloud.cn", "", "iotc", 42, "tok"); err == nil {
		t.Fatal("expected error for incomplete merge request identity")
	}
}

func TestRdcloudValidateToken(t *testing.T) {
	t.Run("probes the capability-open api when configured", func(t *testing.T) {
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			if r.Header.Get("account") != "acct" || r.Header.Get("time-stamp") == "" || r.Header.Get("authorization") == "" {
				t.Errorf("missing signature headers: %v", r.Header)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"code":"0","data":[]}`)
		}))
		defer srv.Close()
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"}))

		acct, err := rdcloudProvider{}.ValidateToken(context.Background(), "https://code.srdcloud.cn", "sso-token")
		if err != nil {
			t.Fatalf("ValidateToken: %v", err)
		}
		if acct.Login != "rdcloud" {
			t.Errorf("login = %q, want rdcloud", acct.Login)
		}
		if gotPath != "/api/usercenterbackend/srdefadmin/v1/list-projects-by-project" {
			t.Errorf("probed path = %q", gotPath)
		}
	})

	t.Run("maps rejected credentials to ErrUnauthorized", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			body   string
		}{
			{"http 401", http.StatusUnauthorized, `{}`},
			{"http 403", http.StatusForbidden, `{}`},
			{"business 401", http.StatusOK, `{"code":"401","message":"unauthorized"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer srv.Close()
				withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"}))

				if _, err := (rdcloudProvider{}).ValidateToken(context.Background(), "https://code.srdcloud.cn", "sso-token"); !errors.Is(err, ErrUnauthorized) {
					t.Fatalf("err = %v, want ErrUnauthorized", err)
				}
			})
		}
	})

	t.Run("other platform failures stay opaque", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"}))

		_, err := (rdcloudProvider{}).ValidateToken(context.Background(), "https://code.srdcloud.cn", "sso-token")
		if err == nil || errors.Is(err, ErrUnauthorized) {
			t.Fatalf("err = %v, want an opaque failure", err)
		}
	})

	t.Run("accepts without capability-open credentials", func(t *testing.T) {
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{}))
		acct, err := rdcloudProvider{}.ValidateToken(context.Background(), "https://code.srdcloud.cn", "sso-token")
		if err != nil || acct.Login != "rdcloud" {
			t.Fatalf("acct=%+v err=%v", acct, err)
		}
	})

	t.Run("rejects an empty token", func(t *testing.T) {
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{}))
		if _, err := (rdcloudProvider{}).ValidateToken(context.Background(), "https://code.srdcloud.cn", "  "); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("err = %v, want ErrUnauthorized", err)
		}
	})
}

func TestRdcloudRepositoryReadable(t *testing.T) {
	newServer := func(t *testing.T, status int, body string) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/codebackend/codeoutward/srdcode/v2/repoDetail" {
				t.Errorf("unexpected path %q", r.URL.Path)
			}
			if r.URL.Query().Get("repoFullName") != "zzzhhw/iotc" {
				t.Errorf("repoFullName = %q", r.URL.Query().Get("repoFullName"))
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("readable", func(t *testing.T) {
		srv := newServer(t, http.StatusOK, `{"code":"200","data":{"id":1,"repoFullName":"zzzhhw/iotc"}}`)
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"}))
		ok, err := rdcloudProvider{}.RepositoryReadable(context.Background(), "https://code.srdcloud.cn", "zzzhhw", "iotc", "tok")
		if err != nil || !ok {
			t.Fatalf("readable=%t err=%v, want true/nil", ok, err)
		}
	})

	t.Run("different repository is not readable", func(t *testing.T) {
		srv := newServer(t, http.StatusOK, `{"code":"200","data":{"id":1,"repoFullName":"other/repo"}}`)
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"}))
		ok, err := rdcloudProvider{}.RepositoryReadable(context.Background(), "https://code.srdcloud.cn", "zzzhhw", "iotc", "tok")
		if err != nil || ok {
			t.Fatalf("readable=%t err=%v, want false/nil", ok, err)
		}
	})

	t.Run("not found is not readable", func(t *testing.T) {
		srv := newServer(t, http.StatusNotFound, `{}`)
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{BaseURL: srv.URL, Account: "acct", Secret: "sec"}))
		ok, err := rdcloudProvider{}.RepositoryReadable(context.Background(), "https://code.srdcloud.cn", "zzzhhw", "iotc", "tok")
		if err != nil || ok {
			t.Fatalf("readable=%t err=%v, want false/nil", ok, err)
		}
	})

	t.Run("without capability-open credentials falls back to the allowlist", func(t *testing.T) {
		withRdcloudOpenAPI(t, srdcloud.NewClient(srdcloud.Config{}))
		ok, err := rdcloudProvider{}.RepositoryReadable(context.Background(), "https://code.srdcloud.cn", "zzzhhw", "iotc", "tok")
		if err != nil || !ok {
			t.Fatalf("readable=%t err=%v, want true/nil", ok, err)
		}
	})
}
