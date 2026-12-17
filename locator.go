// SPDX-FileCopyrightText: Copyright 2025 Carabiner Systems, Inc
// SPDX-License-Identifier: Apache-2.0

// Package vcslocator offers functions and tools to parse SPDX VCS locator strings
// and access data referenced by them.
package vcslocator

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/helper/iofs"
	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

const (
	sha1Pattern      = "^[a-f0-9]{40}$"
	sha1ShortPattern = "^[a-f0-9]{7}$"

	// Supported transport strings
	TransportSSH   = "ssh"
	TransportHTTPS = "https"
	TransportFile  = "file"

	ToolGit = "git"
)

var (
	sha1Regex      = regexp.MustCompile(sha1Pattern)
	sha1ShortRegex = regexp.MustCompile(sha1ShortPattern)
)

// Locator is a type that wraps a VCS locator string to add functionality to it.
type Locator string

// NewFromPath builds a file:// Locator from a native filesystem path. It is
// the inverse of Locator.LocalPath: backslashes are normalized to forward
// slashes, and Windows drive-letter paths (e.g. "C:\foo\bar") are prefixed
// with an extra slash so the drive letter isn't parsed as a URL scheme
// (file:///C:/foo/bar). The input is treated as a pure filesystem path;
// "@ref" or "#subpath" suffixes are not interpreted.
func NewFromPath(path string) Locator {
	// Always normalize backslashes so Windows paths work regardless of the
	// host GOOS (filepath.ToSlash is a no-op on non-Windows).
	p := strings.ReplaceAll(path, `\`, "/")
	if p != "" && !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return Locator("file://" + p)
}

// LocalPath returns the native filesystem path for a file:// locator, suitable
// for passing to os.Open, go-git's PlainOpen, and other local-path APIs. On
// Windows the parsed path takes the URL form "/C:/foo/bar"; this returns
// "C:/foo/bar" so the path isn't misread as drive-relative. For locators whose
// transport is not "file" the return value is an empty string. Returns an
// error only if the locator fails to parse.
func (l Locator) LocalPath(funcs ...fnOpt) (string, error) {
	components, err := l.Parse(funcs...)
	if err != nil {
		return "", err
	}
	if components.Transport != TransportFile {
		return "", nil
	}
	p := components.RepoPath
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return p, nil
}

const slugRegexPattern = `^[-A-Za-z0-9_]+/[-A-Za-z0-9_]+$`

var slugRegex = regexp.MustCompile(slugRegexPattern)

// Parse a VCS locator and returns its components
func (l Locator) Parse(funcs ...fnOpt) (*Components, error) {
	// For reference, the format is:
	// <vcs_tool>+<transport>://<host_name>[/<path_to_repository>][@<revision_tag_or_branch>][#<sub_path>]
	opts := defaultOptions
	for _, fn := range funcs {
		if err := fn(&opts); err != nil {
			return nil, err
		}
	}

	if l == "" {
		return nil, errors.New("locator is an empty string")
	}

	var transportIsFile bool
	if strings.HasPrefix(string(l), TransportFile+"://") {
		transportIsFile = true
	}

	// Parse the url, pretriming the file schema if it's there
	u, err := url.Parse(strings.TrimPrefix(string(l), TransportFile+"://"))
	if err != nil {
		return nil, err
	}

	// Here, we detect if we are dealing with a github repo slug:
	// .. we ONLY treat is a such if there is no hostname, no scheme and....
	if u.Hostname() == "" && u.Scheme == "" && u.Path != "" {
		path, ref, _ := strings.Cut(u.Path, "@")
		// ... we have a path that matches the slug regex (org/repo)
		if slugRegex.MatchString(path) {
			tag, branch, commitSha := parseRefString(ref, &opts)
			return &Components{
				Tool:      ToolGit,
				Transport: TransportHTTPS,
				Hostname:  "github.com",
				RepoPath:  path,
				RefString: ref,
				Tag:       tag,
				Branch:    branch,
				Commit:    commitSha,
				SubPath:   strings.TrimPrefix(u.Fragment, "/"),
			}, nil
		}
	}

	// Cut the ref from the path
	path, ref, _ := strings.Cut(u.Path, "@")

	tool, transp, si := strings.Cut(u.Scheme, "+")
	// Synth the file schema to capture all into the path early
	if transportIsFile {
		transp = TransportFile
		tool = ToolGit
		si = true
	}

	if !si {
		transp = tool
		if transp != TransportHTTPS && transp != TransportSSH && transp != TransportFile {
			return nil, fmt.Errorf("only locators with a https, ssh or file transport are supported")
		}
		tool = ""
	}

	tag, branch, commitSha := parseRefString(ref, &opts)
	hostname := u.Hostname()

	// If there is a hostname in a file URI, prepend it to the path
	if transp == TransportFile && hostname != "" {
		if path == "" {
			path = u.Hostname()
		} else {
			path = u.Hostname() + "/" + strings.TrimPrefix(path, "/")
		}
		hostname = ""
	}

	if path == "" && transp == TransportFile {
		return nil, fmt.Errorf("unable to parse path from file:// locator")
	}

	return &Components{
		Tool:      tool,
		Transport: transp,
		Hostname:  hostname,
		RepoPath:  path,
		RefString: ref,
		Tag:       tag,
		Branch:    branch,
		Commit:    commitSha,
		SubPath:   strings.TrimPrefix(u.Fragment, "/"),
	}, nil
}

// parseRefString parses a reference string and tries to determine if its a
// branch, a tag or a commit.
//
//	// TODO(puerco): Ensure this follows `man gitrevisions` > SPECIFYING REVISIONS
func parseRefString(ref string, opts *options) (tag, branch, commitSha string) {
	// If the ref looks like a commit, we treat it as such. Other reference
	// types can be addressed by specifying the full path string (ie refs/tags/XX).
	if sha1Regex.MatchString(ref) || sha1ShortRegex.MatchString(ref) {
		commitSha = ref
	}

	switch {
	case strings.HasPrefix(ref, "refs/tags/"):
		tag = strings.TrimPrefix(ref, "refs/tags/")
	case strings.HasPrefix(ref, "refs/heads/"):
		branch = strings.TrimPrefix(ref, "refs/heads/")
	case commitSha == "" && opts.RefIsBranch:
		branch = ref
	case commitSha == "" && !opts.RefIsBranch && !strings.HasPrefix(ref, "refs/"):
		tag = ref
	}

	return tag, branch, commitSha
}

// ErrRefNotFound is returned when the git reference a locator points to
// does not exist in the repository, for example the notes reference of a
// repository that has no notes yet. It can be checked with errors.Is on the
// errors returned by the clone and copy functions.
var ErrRefNotFound = errors.New("reference not found in repository")

// refError wraps the errors go-git returns when a reference is missing
// from the repository with ErrRefNotFound. Other errors are returned as is.
func refError(err error) error {
	if errors.Is(err, git.NoMatchingRefSpecError{}) || errors.Is(err, plumbing.ErrReferenceNotFound) {
		return fmt.Errorf("%w: %w", ErrRefNotFound, err)
	}
	return err
}

// CloneRepository clones the repository defined by the locator to a path.
func CloneRepository[T ~string](locator T, funcs ...fnOpt) (fs.FS, error) {
	opts := defaultOptions
	for _, fn := range funcs {
		if err := fn(&opts); err != nil {
			return nil, err
		}
	}

	// Create the locator and parse
	l := Locator(locator)
	components, err := l.Parse(funcs...)
	if err != nil {
		return nil, fmt.Errorf("parsing locator: %w", err)
	}

	if components.Tool != ToolGit {
		return nil, errors.New("only git locators are supported for cloning")
	}

	// Branches and tags are safe to fetch when cloning. This is not the case
	// of notes, for example so we only pass a reference to clone if we're
	// dealing with a brach or tag.
	var reference plumbing.ReferenceName
	switch {
	case components.Branch != "":
		reference = plumbing.NewBranchReferenceName(components.Branch)
	case components.Tag != "":
		reference = plumbing.NewTagReferenceName(components.Tag)
	}

	var fsobj billy.Filesystem
	if opts.ClonePath == "" {
		fsobj = memfs.New()
	} else {
		fsobj = osfs.New(opts.ClonePath)
	}

	// For the file transport RepoURL returns the full file:// URL so that
	// go-git uses the local transport. Passing a bare path can cause go-git
	// to misinterpret it (e.g. on Windows, D:/path looks like an SCP-style
	// SSH URL host:path).
	repourl := components.RepoURL()

	// Resolve the credentials: the system's if enabled, and those given in
	// the options either way.
	auth, err := authForTransport(components.Transport, &opts)
	if err != nil {
		return nil, fmt.Errorf("getting git auth method: %w", err)
	}

	// When no branch or tag was requested but we have a ref to resolve
	// ourselves (e.g. for git notes), we don't need the default branch at all.
	//
	// Cloning it (even shallow) transfers the entire worktree at HEAD which
	// is very expensive on large repos.
	//
	// Instead we initialize an empty repo and shallow fetch only the target
	// ref, then resolve and check out the commit it points.
	resolveRefLater := reference == "" && components.Commit == "" && components.RefString != ""

	var repo *git.Repository
	if resolveRefLater {
		repo, err = git.Init(newStorage(opts.MaxSize), fsobj)
		if err != nil {
			return nil, fmt.Errorf("initializing repo: %w", err)
		}

		if _, err = repo.CreateRemote(&config.RemoteConfig{
			Name: "origin",
			URLs: []string{repourl},
		}); err != nil {
			return nil, fmt.Errorf("creating remote: %w", err)
		}

		// Fetch only the target ref (e.g. refs/notes/commits).
		if err = repo.FetchContext(opts.context(), &git.FetchOptions{
			Auth:  auth,
			Depth: 1,
			RefSpecs: []config.RefSpec{
				config.RefSpec(fmt.Sprintf("%s:%s", components.RefString, components.RefString)),
			},
		}); err != nil {
			return nil, fmt.Errorf("fetching ref %q: %w", components.RefString, refError(err))
		}
	} else if sha1Regex.MatchString(components.Commit) {
		// A locator pinned to a full commit hash needs that commit and
		// nothing else, so fetch it alone. A nil repo means the remote
		// would not serve it and we clone below.
		repo, err = fetchCommit(opts.context(), fsobj, repourl, auth, components.Commit, opts.MaxSize)
		if err != nil {
			return nil, err
		}
	}

	if repo == nil {
		// Make a clone of the repo to memory
		repo, err = git.CloneContext(opts.context(), newStorage(opts.MaxSize), fsobj, &git.CloneOptions{
			URL:  repourl,
			Auth: auth,
			// Progress:      os.Stdout,
			ReferenceName: reference,
			SingleBranch:  true,
			// RecurseSubmodules: 0,
			// ShallowSubmodules: false,
		})
		if err != nil {
			return nil, fmt.Errorf("cloning repo: %w", refError(err))
		}
	}

	commitHash := components.Commit
	// Resolve the ref we fetched ourselves (eg git notes) to a commit hash.
	if resolveRefLater {
		ref, err := repo.Reference(plumbing.ReferenceName(components.RefString), true)
		if err != nil {
			return nil, fmt.Errorf("resolving reference %q: %w", components.RefString, err)
		}

		hach, err := repo.ResolveRevision(plumbing.Revision(ref.Name().String()))
		if err != nil {
			return nil, fmt.Errorf("resolving latest revision on %q to commit: %w", ref.Name().String(), err)
		}
		commitHash = hach.String()
	}

	// If a revision was specified, check it out
	if commitHash != "" {
		// Resolve the revision to its full hash, this expands short shas
		hash, err := repo.ResolveRevision(plumbing.Revision(commitHash))
		if err != nil {
			return nil, fmt.Errorf("resolving commit %s: %w", commitHash, err)
		}

		wt, err := repo.Worktree()
		if err != nil {
			return nil, fmt.Errorf("getting repository worktree: %w", err)
		}

		if err = wt.Checkout(&git.CheckoutOptions{
			Hash: *hash,
		}); err != nil {
			return nil, fmt.Errorf("checking out commit %s: %w", commitHash, err)
		}
	}

	return iofs.New(fsobj), nil
}

// pinnedCommitRef is the local reference a commit fetched on its own is
// stored under. It keeps the commit reachable in the repository; nothing
// reads it back.
const pinnedCommitRef = "refs/vcslocator/pinned"

// fetchCommit fetches a single commit, without its history, into a new
// repository whose worktree is fsobj. The clone it replaces transfers the
// whole history of the default branch only to check the commit out of it.
//
// Serving a commit by its hash is up to the remote: git servers refuse it
// unless configured to allow it, and a commit no reference leads to may be
// refused even then. When the remote will not serve the commit fetchCommit
// returns a nil repository and no error, and the caller falls back to
// cloning. Nothing has been written to fsobj at that point. An error is
// only returned when the context is done, as cloning would fail too.
func fetchCommit(
	ctx context.Context, fsobj billy.Filesystem, repourl string, auth transport.AuthMethod, commit string, maxSize int64,
) (*git.Repository, error) {
	repo, err := git.Init(newStorage(maxSize), fsobj)
	if err != nil {
		return nil, fmt.Errorf("initializing repo: %w", err)
	}

	if _, err = repo.CreateRemote(&config.RemoteConfig{
		Name: "origin",
		URLs: []string{repourl},
	}); err != nil {
		return nil, fmt.Errorf("creating remote: %w", err)
	}

	if err = repo.FetchContext(ctx, &git.FetchOptions{
		Auth:  auth,
		Depth: 1,
		Tags:  git.NoTags,
		RefSpecs: []config.RefSpec{
			config.RefSpec(fmt.Sprintf("%s:%s", commit, pinnedCommitRef)),
		},
	}); err != nil {
		// A commit too large to fetch on its own is too large to clone.
		if ctx.Err() != nil || errors.Is(err, ErrTooLarge) {
			return nil, fmt.Errorf("fetching commit %s: %w", commit, err)
		}
		return nil, nil //nolint:nilnil // no repository and no error means fall back to cloning
	}

	return repo, nil
}

// ReadFromRepo opens a git repository by walking up from startDir toward the
// filesystem root (or the directory set via WithTopLevelPath) and returns a
// VCS Locator built from the repository's origin remote URL and current HEAD.
func ReadFromRepo(startDir string, funcs ...fnOpt) (Locator, error) {
	opts := defaultOptions
	for _, fn := range funcs {
		if err := fn(&opts); err != nil {
			return "", err
		}
	}

	// Resolve the start directory to its real path so we can detect symlink
	// divergence on every step upward.
	realStart, err := filepath.EvalSymlinks(startDir)
	if err != nil {
		return "", fmt.Errorf("resolving start directory: %w", err)
	}
	realStart, err = filepath.Abs(realStart)
	if err != nil {
		return "", fmt.Errorf("computing absolute path: %w", err)
	}

	// Determine the stop boundary.
	stopAt := string(os.PathSeparator)
	if opts.TopLevelPath != "" {
		stopAt, err = filepath.Abs(opts.TopLevelPath)
		if err != nil {
			return "", fmt.Errorf("resolving top-level path: %w", err)
		}
		stopAt, err = filepath.EvalSymlinks(stopAt)
		if err != nil {
			return "", fmt.Errorf("resolving top-level path symlinks: %w", err)
		}

		// The top-level path must be a prefix of (or equal to) the start path.
		rel, err := filepath.Rel(stopAt, realStart)
		if err != nil || strings.HasPrefix(rel, "..") {
			return "", fmt.Errorf("top-level path %q is not a parent of start directory %q", opts.TopLevelPath, startDir)
		}
	}

	// Walk upward looking for a git repository.
	current := realStart
	for {
		// Verify the resolved path hasn't diverged from the original path
		// hierarchy (e.g. a symlink pointing outside the tree).
		resolved, err := filepath.EvalSymlinks(current)
		if err != nil {
			return "", fmt.Errorf("resolving path %q: %w", current, err)
		}
		if resolved != current {
			return "", fmt.Errorf("path diverged via symlink: %q resolves to %q", current, resolved)
		}

		repo, err := git.PlainOpen(current)
		if err == nil {
			return locatorFromRepo(repo)
		}

		// If we've reached the stop boundary, give up.
		if current == stopAt {
			break
		}

		parent := filepath.Dir(current)
		if parent == current {
			// Reached filesystem root.
			break
		}
		current = parent
	}

	return "", fmt.Errorf("no git repository found between %q and %q", startDir, stopAt)
}

// locatorFromRepo builds a Locator from an open git repository by reading
// the "origin" remote URL and the current HEAD reference.
func locatorFromRepo(repo *git.Repository) (Locator, error) {
	remote, err := repo.Remote("origin")
	if err != nil {
		return "", fmt.Errorf("reading origin remote: %w", err)
	}

	urls := remote.Config().URLs
	if len(urls) == 0 {
		return "", errors.New("origin remote has no URLs")
	}
	remoteURL := urls[0]

	head, err := repo.Head()
	if err != nil {
		return "", fmt.Errorf("reading HEAD: %w", err)
	}

	ref := head.Hash().String()
	if head.Name().IsBranch() {
		ref = head.Name().String()
	}

	// Normalise the remote URL into a locator string.
	locatorStr, err := remoteURLToLocator(remoteURL, ref)
	if err != nil {
		return "", err
	}

	return Locator(locatorStr), nil
}

// remoteURLToLocator converts a git remote URL (HTTPS or SSH) and a ref into
// a VCS locator string.
func remoteURLToLocator(rawURL, ref string) (string, error) {
	// Handle SCP-style SSH URLs: git@host:org/repo.git
	if strings.Contains(rawURL, "@") && strings.Contains(rawURL, ":") && !strings.Contains(rawURL, "://") {
		parts := strings.SplitN(rawURL, ":", 2)
		hostPart := strings.SplitN(parts[0], "@", 2)
		if len(hostPart) != 2 || len(parts) != 2 {
			return "", fmt.Errorf("unable to parse SSH URL %q", rawURL)
		}
		path := strings.TrimSuffix(parts[1], ".git")
		return fmt.Sprintf("git+ssh://%s/%s@%s", hostPart[1], path, ref), nil
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parsing remote URL: %w", err)
	}

	path := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git")

	switch u.Scheme {
	case TransportHTTPS, "http":
		return fmt.Sprintf("git+https://%s/%s@%s", u.Hostname(), path, ref), nil
	case "ssh":
		return fmt.Sprintf("git+ssh://%s/%s@%s", u.Hostname(), path, ref), nil
	case "file", "":
		return fmt.Sprintf("file://%s@%s", u.Path, ref), nil
	default:
		return "", fmt.Errorf("unsupported remote URL scheme %q", u.Scheme)
	}
}
