package daemon

import (
	"github.com/multica-ai/multica/server/internal/daemon/repocache"
)

// gitCACertSetter is implemented by repocache.Cache. It is optional so test
// doubles of repoCacheBackend do not have to implement it.
type gitCACertSetter interface {
	SetExtraCACerts(pemCerts string) error
}

// gitCredentialSetter is implemented by repocache.Cache. It is optional so
// test doubles of repoCacheBackend do not have to implement it.
type gitCredentialSetter interface {
	SetGitCredentials(creds map[string]repocache.GitCredential) error
}

// applyGitCACerts hands the server's extra CA certificates to the repo cache,
// which makes git trust them for clone, fetch, and agents' push. It runs on
// registration and on every workspace repo refresh (which precedes each
// checkout), so a CA rotated on the server reaches the daemon without a
// restart. An empty value removes a previously applied bundle.
func (d *Daemon) applyGitCACerts(pemCerts string) {
	cache, ok := d.repoCache.(gitCACertSetter)
	if !ok {
		return
	}
	err := cache.SetExtraCACerts(pemCerts)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if prev := d.gitCALastErr.Swap(&msg); err != nil && (prev == nil || *prev != msg) {
		d.logger.Warn("git CA: could not apply server CA certificates; repositories on hosts with a private CA may fail to sync", "error", err)
	}
}

// applyGitCredentials hands the server's decrypted git credentials to the
// repo cache, which installs a credential helper for git HTTPS operations
// (clone, fetch, push). It runs on registration and on every workspace repo
// refresh, so credentials rotated on the server reach the daemon without a
// restart. An empty map removes a previously applied helper, so git falls
// back to the machine's own credential helpers (gh, GCM, etc.).
func (d *Daemon) applyGitCredentials(creds map[string]repocache.GitCredential) {
	cache, ok := d.repoCache.(gitCredentialSetter)
	if !ok {
		return
	}
	if err := cache.SetGitCredentials(creds); err != nil {
		d.logger.Warn("git credentials: could not apply server git credentials; repositories on configured hosts may fail to authenticate", "error", err)
	}
}
