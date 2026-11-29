// Package gitinfo reports the local checkout's revision for operation provenance.
package gitinfo

import (
	"context"
	"os/exec"
	"strings"
)

// Revision returns HEAD's short SHA, suffixed with +dirty when tracked or
// untracked files differ. Git-ignored files are excluded, as in git status;
// this is checkout provenance, not a digest of the staged release payload.
// If either HEAD or working-tree state is unavailable, it makes no claim.
func Revision(ctx context.Context, dir string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--short=7", "HEAD").Output()
	if err != nil {
		return ""
	}
	revision := strings.TrimSpace(string(out))
	status, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", dir,
		"status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none").Output()
	if err != nil {
		return ""
	}
	if len(status) > 0 {
		revision += "+dirty"
	}
	return revision
}

// Commit returns HEAD's full object name when the checkout is clean, and ""
// otherwise. It is the claim made to systems outside the host, such as GitHub
// deployments, that the deployed configuration is exactly this commit: a
// dirty tree cannot make that claim, and an unknown state makes no claim.
func Commit(ctx context.Context, dir string) string {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "HEAD").Output()
	if err != nil {
		return ""
	}
	commit := strings.TrimSpace(string(out))
	if !fullObjectName(commit) {
		return ""
	}
	status, err := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", dir,
		"status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none").Output()
	if err != nil || len(status) > 0 {
		return ""
	}
	return commit
}

// fullObjectName accepts a SHA-1 or SHA-256 object name in lower-case hex.
func fullObjectName(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RemoteURLs lists the checkout's remote URLs, or nil when it has none or is
// not a checkout.
func RemoteURLs(ctx context.Context, dir string) []string {
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "config", "--get-regexp", `^remote\..*\.url$`).Output()
	if err != nil {
		return nil
	}
	var urls []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if _, url, ok := strings.Cut(line, " "); ok && url != "" {
			urls = append(urls, url)
		}
	}
	return urls
}
