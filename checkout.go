package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type project struct {
	Repository string            `json:"repository"`
	Branch     string            `json:"branch"`
	TokenFile  string            `json:"token_file"`
	Images     map[string]string `json:"images"`
}

type mirror struct {
	project
	dir, remote   string
	parent, clean *generation
	used          time.Time
}

var (
	repository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
	commitID   = regexp.MustCompile(`^[a-f0-9]{40}$`)
	pullNumber = regexp.MustCompile(`^[1-9][0-9]*$`)
	imageName  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	imageRef   = regexp.MustCompile(`^([a-z0-9]+(-[a-z0-9]+)*\.)+[a-z0-9]+(:[0-9]+)?(/[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*)+@sha256:[a-f0-9]{64}$`)
	errImage   = errors.New("image requires checkout: snapshot and a name approved for this pipeline")
)

func (p project) checkImages() error {
	for name, ref := range p.Images {
		// SmolVM also accepts local paths, archives and stdin. Only an explicit
		// registry and digest in the operator's map can reach --image.
		if !imageName.MatchString(name) || !imageRef.MatchString(ref) {
			return fmt.Errorf("invalid image %q: expected a short name and registry/repository@sha256:digest", name)
		}
	}
	return nil
}

func readProjects(path, root string) (map[string]*mirror, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	var projects map[string]project
	if err := dec.Decode(&projects); err != nil {
		return nil, fmt.Errorf("projects: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF || projects == nil {
		return nil, errors.New("expected a single projects object")
	}
	result := make(map[string]*mirror)
	for id, p := range projects {
		if !pipelineID.MatchString(id) || !repository.MatchString(p.Repository) || strings.HasSuffix(p.Repository, ".git") || p.Branch == "" || (p.TokenFile != "" && !filepath.IsAbs(p.TokenFile)) {
			return nil, fmt.Errorf("invalid project %q: expected a pipeline UUID, owner/repo, branch and optional absolute token_file", id)
		}
		if err := p.checkImages(); err != nil {
			return nil, fmt.Errorf("project %q: %w", id, err)
		}
		result[id] = &mirror{project: p, dir: filepath.Join(root, id), remote: "https://github.com/" + p.Repository + ".git"}
	}
	return result, nil
}

// Only the host's Git binary, fixed arguments and a bare object store are
// involved. In particular, never run checkout, hooks or filters on the host.
func (m *mirror) git(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = m.dir
	cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func (m *mirror) fetch(ctx context.Context, branch, pr string) (string, error) {
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		return "", err
	}
	for _, ref := range []string{m.Branch, branch} {
		if strings.HasPrefix(ref, "-") || ref == "HEAD" || m.git(ctx, "check-ref-format", "refs/heads/"+ref).Run() != nil {
			return "", errors.New("invalid branch")
		}
	}
	if err := m.git(ctx, "init", "--bare", "-q").Run(); err != nil {
		return "", fmt.Errorf("init mirror: %w", err)
	}
	args := []string{"-c", "http.followRedirects=false", "fetch", "--no-tags", "--no-recurse-submodules", "--atomic", "--no-auto-maintenance", m.remote,
		"+refs/heads/" + m.Branch + ":refs/smolkite/default"}
	if branch != m.Branch {
		args = append(args, "+refs/heads/"+branch+":refs/smolkite/job")
	}
	if pr != "" {
		args = append(args, "+refs/pull/"+pr+"/head:refs/smolkite/pull")
	}
	cmd := m.git(ctx, args...)
	if m.TokenFile != "" {
		data, err := os.ReadFile(m.TokenFile)
		if err != nil || strings.TrimSpace(string(data)) == "" {
			return "", errors.New("missing Git credential")
		}
		auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + strings.TrimSpace(string(data))))
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+auth)
	}
	// Do not forward remote stderr or trust an old ref after a failed fetch.
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("fetch %s: %w", m.Repository, err)
	}
	return m.tip(ctx, "default")
}

func (m *mirror) tip(ctx context.Context, ref string) (string, error) {
	out, err := m.git(ctx, "rev-parse", "--verify", "refs/smolkite/"+ref+"^{commit}").Output()
	return strings.TrimSpace(string(out)), err
}

func (p project) matchesRepo(url string) bool {
	repo := strings.TrimSuffix(url, ".git")
	return repo == "git@github.com:"+p.Repository || repo == "https://github.com/"+p.Repository
}

type snapshot struct {
	base, image string
}

func (m *mirror) snapshot(ctx context.Context, env map[string]string, dest string) (snapshot, error) {
	branch, sha := env["BUILDKITE_BRANCH"], env["BUILDKITE_COMMIT"]
	if !m.matchesRepo(env["BUILDKITE_REPO"]) || env["BUILDKITE_PIPELINE_DEFAULT_BRANCH"] != m.Branch ||
		env["BUILDKITE_TAG"] != "" || !commitID.MatchString(sha) {
		return snapshot{}, errors.New("snapshot requires the configured repository, default branch and full commit ID")
	}
	pr := env["BUILDKITE_PULL_REQUEST"]
	if pr == "false" {
		pr = ""
	} else {
		source := env["BUILDKITE_PULL_REQUEST_REPO"]
		merge := env["BUILDKITE_PULL_REQUEST_USING_MERGE_REFSPEC"]
		if m.TokenFile != "" || !pullNumber.MatchString(pr) || env["BUILDKITE_PIPELINE_PROVIDER"] != "github" ||
			branch == m.Branch || env["BUILDKITE_PULL_REQUEST_BASE_BRANCH"] != m.Branch ||
			(!m.matchesRepo(source) && strings.TrimSuffix(source, ".git") != "git://github.com/"+m.Repository) ||
			env["BUILDKITE_REFSPEC"] != "" || (merge != "" && merge != "false") {
			return snapshot{}, errors.New("expected a same-repository GitHub PR head on a public project")
		}
	}
	base, err := m.fetch(ctx, branch, pr)
	if err != nil {
		return snapshot{}, err
	}
	if pr != "" {
		// GitHub publishes pull refs for forks too. The agent skips branch
		// verification on PRs, so pin both freshly fetched tips here.
		for _, ref := range []string{"job", "pull"} {
			tip, err := m.tip(ctx, ref)
			if err != nil || tip != sha {
				return snapshot{}, errors.New("commit must match both the source branch and PR head")
			}
		}
	} else {
		tip := base
		if branch != m.Branch {
			tip = "refs/smolkite/job"
		}
		kind, err := m.git(ctx, "cat-file", "-t", sha).Output()
		if err != nil || string(kind) != "commit\n" || m.git(ctx, "merge-base", "--is-ancestor", sha, tip).Run() != nil {
			return snapshot{}, errors.New("commit not on the requested branch")
		}
	}
	config, err := m.config(ctx, sha)
	if err != nil {
		return snapshot{}, err
	}
	if config.Checkout == "" && m.TokenFile == "" {
		return snapshot{}, nil // A public commit from before the project opted in.
	}
	if config.Checkout != "snapshot" {
		return snapshot{}, errors.New("mapped project requires checkout: snapshot in .buildkite/smolkite.yml")
	}
	return snapshot{base: base, image: config.Image}, m.pack(ctx, sha, dest)
}

type projectConfig struct {
	Checkout string
	Image    string
	Prepare  *struct{ Inputs []string }
}

func (m *mirror) config(ctx context.Context, sha string) (projectConfig, error) {
	var config projectConfig
	const path = ".buildkite/smolkite.yml"
	entry, err := m.git(ctx, "ls-tree", sha, "--", path).Output()
	if err != nil || len(entry) == 0 {
		return config, err
	}
	object := sha + ":" + path
	size, err := m.git(ctx, "cat-file", "-s", object).Output()
	n, parseErr := strconv.Atoi(strings.TrimSpace(string(size)))
	if err != nil || parseErr != nil || n > 64<<10 || !strings.HasPrefix(string(entry), "100") {
		return config, errors.New("expected a regular .buildkite/smolkite.yml of at most 64 KiB")
	}
	data, err := m.git(ctx, "cat-file", "blob", object).Output()
	if err != nil || yaml.Unmarshal(data, &config) != nil {
		return config, errors.New("cannot read .buildkite/smolkite.yml")
	}
	if config.Image != "" && (config.Checkout != "snapshot" || m.Images[config.Image] == "") {
		return config, errImage
	}
	return config, nil
}

// Enumerate the tree, not the commit's parents. The output must be usable
// without a mirror, alternates or access to any other revision.
func (m *mirror) pack(ctx context.Context, sha, dest string) error {
	f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	list := m.git(ctx, "rev-list", "--objects", "--no-object-names", sha+"^{tree}")
	pack := m.git(ctx, "pack-objects", "--stdout", "--threads=1")
	input, err := pack.StdinPipe()
	if err == nil {
		pack.Stdout = f
		err = pack.Start()
	}
	if err == nil {
		list.Stdout = input
		if _, err = fmt.Fprintln(input, sha); err == nil {
			err = list.Run()
		}
		err = errors.Join(err, input.Close(), pack.Wait())
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return errors.Join(fmt.Errorf("pack commit: %w", err), os.Remove(dest))
	}
	return nil
}
