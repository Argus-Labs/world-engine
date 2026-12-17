package wiregen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/argus-labs/world-engine/world/wire"
)

// ErrRevision reports a released lock named by something git does not know as a commit.
var ErrRevision = errors.New("wiregen: not a git revision")

// ReleasedLock reads from git a lock that has shipped, for [wire.Lock.CheckLineage]. spec names
// it: a revision, such as a release tag or origin/main, for the lock at lockPath as that revision
// has it; or REV:PATH, for a lock that was at another path then, with PATH as git reads it: from
// the top of the repository, or from dir when it starts with ./ or ../. Empty dir is the current
// directory. where is the lock as git names it, REV:PATH, for messages.
//
// When the revision holds no lock at that path it returns a nil lock and no error: nothing was
// released there yet, or the lock has moved since, which REV:PATH covers. When spec names no
// commit it returns an error wrapping ErrRevision, so that a revision a CI checkout lacks is not
// taken for a release with no lock.
func ReleasedLock(ctx context.Context, dir, lockPath, spec string) (*wire.Lock, string, error) {
	rev, path, named := strings.Cut(spec, ":")
	if !named {
		// The lock's path from the top of the repository, as git has it in the working tree.
		prefix, err := git(ctx, filepath.Dir(lockPath), "rev-parse", "--show-prefix")
		if err != nil {
			return nil, spec, err
		}

		dir, path = filepath.Dir(lockPath), strings.TrimRight(prefix, "\r\n")+filepath.Base(lockPath)
	}

	where := rev + ":" + path

	if rev == "" {
		return nil, where, fmt.Errorf("%w: %q names no revision", ErrRevision, spec)
	}

	if found, err := gitHas(ctx, dir, rev+"^{commit}"); err != nil || !found {
		return nil, where, errors.Join(
			fmt.Errorf("%w: git knows no commit %q (in a shallow clone, fetch it first)", ErrRevision, rev), err)
	}

	if found, err := gitHas(ctx, dir, where); err != nil || !found {
		return nil, where, err
	}

	text, err := git(ctx, dir, "cat-file", "--end-of-options", "blob", where)
	if err != nil {
		return nil, where, err
	}

	lock, err := wire.ParseLock(text)
	if err != nil {
		return nil, where, fmt.Errorf("%s: %w", where, err)
	}

	return lock, where, nil
}

// gitHas reports whether git, in dir, knows the object a revision or REV:PATH names.
func gitHas(ctx context.Context, dir, object string) (bool, error) {
	_, err := git(ctx, dir, "rev-parse", "--verify", "--quiet", "--end-of-options", object)
	if err == nil {
		return true, nil
	}

	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		// What --verify --quiet says for a name that resolves to nothing.
		return false, nil
	}

	return false, err
}

// git runs git in dir and returns what it printed.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir

	var stdout, stderr bytes.Buffer

	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: git %s: %w: %s", ErrSource, strings.Join(args, " "), err,
			strings.TrimSpace(stderr.String()))
	}

	return stdout.String(), nil
}
