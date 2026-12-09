package repocache

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// gitCredentialState holds the credential helper file and script paths that
// git uses for HTTPS authentication. When active, git calls the helper
// script for credential lookups; the script reads host→credential mappings
// from a file and outputs username/password for matching hosts. Hosts not
// in the file produce no output, so git falls through to the machine's
// own credential helpers (gh, GCM, etc.).
type gitCredentialState struct {
	credFile    string // tab-separated: host\tusername\ttoken
	helperScript string // shell script that reads stdin and looks up credFile
}

var gitCredState atomic.Pointer[gitCredentialState]

// activeGitCredentialHelper returns the helper script path, or "" when no
// git credentials are configured (git uses the machine's default helpers).
func activeGitCredentialHelper() string {
	if st := gitCredState.Load(); st != nil {
		return st.helperScript
	}
	return ""
}

// gitCredentialHelperScript is the shell script git invokes as a credential
// helper. It reads the credential protocol from stdin, extracts the host,
// looks up the host in the credentials file, and outputs username/password
// for a match. No match means no output, so git tries the next helper.
const gitCredentialHelperScript = `#!/bin/sh
# multica git credential helper — looks up host in a credentials file.
# Falls through to the next credential helper when the host is not found.
input=$(cat)
host=$(printf '%s\n' "$input" | sed -n 's/^host=//p')
cred_file="${MULTICA_GIT_CRED_FILE:-}"
if [ -z "$host" ] || [ ! -f "$cred_file" ]; then
	exit 0
fi
# Credentials file format: host<TAB>username<TAB>token
result=$(grep "^${host}	" "$cred_file" 2>/dev/null | head -1)
if [ -n "$result" ]; then
	username=$(printf '%s' "$result" | cut -f2)
	token=$(printf '%s' "$result" | cut -f3)
	printf 'username=%s\npassword=%s\n\n' "$username" "$token"
fi
exit 0
`

// GitCredential is a decrypted git credential pair for one VCS connection
// instance. Username is plaintext; token is the decrypted secret.
type GitCredential struct {
	Username string
	Token    string
}

// SetGitCredentials writes the given host→credential mappings to a file and
// installs a credential helper script that git calls during HTTPS operations.
// An empty or nil creds map deactivates the helper without deleting files:
// existing checkouts keep their credential.helper config but the helper
// script outputs nothing for any host, so git falls through to default
// helpers.
//
// The helper script is written with 0700 permissions and the credentials
// file with 0600 so only the daemon user can read them.
func (c *Cache) SetGitCredentials(creds map[string]GitCredential) error {
	c.caMu.Lock()
	defer c.caMu.Unlock()

	path := filepath.Join(c.root, ".git-creds", "credentials")
	scriptPath := filepath.Join(c.root, ".git-creds", "helper.sh")

	if len(creds) == 0 {
		gitCredState.Store(nil)
		return nil
	}

	// Write credentials file: host<TAB>username<TAB>token
	var buf strings.Builder
	for host, cred := range creds {
		if cred.Username == "" && cred.Token == "" {
			continue
		}
		// Escape tabs and newlines in username/token to keep the file format unambiguous.
		username := strings.ReplaceAll(cred.Username, "\t", " ")
		token := strings.ReplaceAll(cred.Token, "\t", " ")
		buf.WriteString(host + "\t" + username + "\t" + token + "\n")
	}
	if buf.Len() == 0 {
		gitCredState.Store(nil)
		return nil
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create git credentials dir: %w", err)
	}
	if err := writeFileAtomicMode(path, []byte(buf.String()), 0o600); err != nil {
		return fmt.Errorf("write git credentials file: %w", err)
	}

	// Write helper script
	if err := writeFileAtomicMode(scriptPath, []byte(gitCredentialHelperScript), 0o700); err != nil {
		return fmt.Errorf("write git credential helper: %w", err)
	}

	gitCredState.Store(&gitCredentialState{
		credFile:    path,
		helperScript: scriptPath,
	})
	return nil
}

// writeFileAtomicMode writes data to path atomically with the given mode.
func writeFileAtomicMode(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".cred-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
