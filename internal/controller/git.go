package controller

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/spro1/resizeback/core"
)

var commitSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// repo is a shallow working tree of one repository branch.
type repo struct {
	dir, base, baseSHA string
	env                []string
}

func clone(ctx context.Context, url, revision, token string) (*repo, error) {
	dir, err := os.MkdirTemp("", "resizeback-")
	if err != nil {
		return nil, err
	}
	r := &repo{dir: dir, env: append(os.Environ(), "GIT_TERMINAL_PROMPT=0")}
	if token != "" {
		// Not in the URL or the arguments: those end up in error messages and process lists.
		auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
		r.env = append(r.env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+auth)
	}
	args := []string{"clone", "--depth", "1"}
	if revision != "" && revision != "HEAD" {
		args = append(args, "--branch", revision)
	}
	if err := r.checkout(ctx, args, url, revision); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return r, nil
}

func (r *repo) checkout(ctx context.Context, args []string, url, revision string) (err error) {
	if _, err = r.git(ctx, append(args, "--", url, ".")...); err != nil {
		if commitSHA.MatchString(revision) { // git only says "remote branch not found"
			return fmt.Errorf("%w: revision %q is a commit, not a branch; a pull request needs a branch to target", core.ErrUnsupported, revision)
		}
		return err
	}
	if r.base, err = r.git(ctx, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return err
	}
	if r.base == "HEAD" { // a tag or a commit cannot receive a pull request
		return fmt.Errorf("%w: revision %q is a tag, not a branch; a pull request needs a branch to target", core.ErrUnsupported, revision)
	}
	r.baseSHA, err = r.git(ctx, "rev-parse", "HEAD")
	return err
}

func (r *repo) git(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// startBranch drops whatever the previous group left behind and starts from the base commit.
func (r *repo) startBranch(ctx context.Context, branch string) error {
	_, err := r.git(ctx, "checkout", "-f", "-B", branch, r.baseSHA)
	return err
}

// commit records only the files we edited. Rendering may leave other changes in the
// tree (downloaded chart dependencies, a rewritten Chart.lock) that are not ours to propose.
func (r *repo) commit(ctx context.Context, files []string, message string) error {
	if _, err := r.git(ctx, append([]string{"add", "--"}, files...)...); err != nil {
		return err
	}
	_, err := r.git(ctx, "-c", "user.name=resizeback", "-c", "user.email=resizeback@users.noreply.github.com",
		"commit", "-m", message)
	return err
}

// reset discards uncommitted edits, so one workload's failure does not leak into the group's branch.
func (r *repo) reset(ctx context.Context) {
	r.git(ctx, "reset", "--hard")
}

// push force-updates the branch. Branch names are deterministic, so an open pull request
// for the same group is updated instead of duplicated.
func (r *repo) push(ctx context.Context, branch string) error {
	_, err := r.git(ctx, "push", "--force", "origin", "HEAD:refs/heads/"+branch)
	return err
}
