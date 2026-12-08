package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/spf13/cobra"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
)

// readyCountBound is how many ready nodes the session-start hook counts in
// one project before it says "or more": one page, never the whole set.
const readyCountBound = 50

// projectListPages bounds how many pages of projects the hook reads while
// matching a checkout to its project.
const projectListPages = 10

func (a *app) hookCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hook",
		Short: "Answer an agent harness's hooks",
		Long: `Commands an agent harness runs from its hooks, reading the hook's JSON input
on stdin. Each prints what the harness should put in the agent's context, or
nothing, and exits 0 whatever happens: a hook runs on every session, most of
them nothing to do with skift.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(a.sessionStartHookCommand())
	return cmd
}

// sessionStartInput is the part of a SessionStart hook's input this reads.
type sessionStartInput struct {
	CWD string `json:"cwd"`
}

func (a *app) sessionStartHookCommand() *cobra.Command {
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "session-start",
		Short: "Say how many nodes are ready in the session's project",
		Long: `Print one line saying how many nodes an agent could claim in the session's
project, and how many of them are p0 or p1. The project is the current one
when --project, $SKIFT_PROJECT or the config file names one; otherwise every
project whose vcs_url is a remote of the git checkout at the input's cwd.

Prints nothing when there is no such project, and nothing when the service
does not answer within --timeout.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			line, err := a.sessionStartLine(ctx, cmd.InOrStdin())
			if err != nil {
				// Diagnostics only: stdout is the agent's context, and the
				// session must start the same whether skift answered or not.
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "skift hook session-start: %v\n", err)
				return nil
			}
			if line != "" {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), line)
			}
			return err
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 2*time.Second, "give up, printing nothing, after this long; keep it under the hook's own timeout")
	return cmd
}

// sessionStartLine is the hook's whole output: empty when the session's
// directory belongs to no project.
func (a *app) sessionStartLine(ctx context.Context, stdin io.Reader) (string, error) {
	var in sessionStartInput
	if err := json.NewDecoder(stdin).Decode(&in); err != nil && err != io.EOF {
		return "", fmt.Errorf("read the hook input: %w", err)
	}
	projects, err := a.currentProjects()
	if err != nil {
		return "", err
	}
	c, err := a.connect()
	if err != nil {
		return "", err
	}
	if len(projects) == 0 {
		remotes, err := gitRemotes(ctx, in.CWD)
		if err != nil || len(remotes) == 0 {
			return "", err
		}
		projects, err = projectsDeliveringTo(ctx, c.Graph.ListProjects, remotes)
		if err != nil || len(projects) == 0 {
			return "", err
		}
	}
	parts := make([]string, 0, len(projects))
	for _, p := range projects {
		res, err := c.Work.Ready(ctx, &skiftv1.ReadyRequest{
			Filter:   &skiftv1.NodeFilter{Projects: []string{p}, AssigneeKind: skiftv1.AssigneeKind_ASSIGNEE_KIND_AGENT},
			PageSize: readyCountBound,
		})
		if err != nil {
			return "", err
		}
		parts = append(parts, readyPart(p, res))
	}
	return "skift: " + strings.Join(parts, "; ") + ".", nil
}

// readyPart says how much is ready in one project, from the first page.
func readyPart(project string, res *skiftv1.ReadyResponse) string {
	nodes := res.GetNodes()
	if len(nodes) == 0 {
		return "nothing ready for an agent in " + project
	}
	count := fmt.Sprint(len(nodes))
	if res.GetNextPageToken() != "" {
		count += " or more"
	}
	noun := "nodes"
	if count == "1" {
		noun = "node"
	}
	part := fmt.Sprintf("%s %s ready for an agent in %s", count, noun, project)
	urgent := 0
	for _, n := range nodes {
		if p := n.GetPriority(); p == skiftv1.Priority_PRIORITY_P0 || p == skiftv1.Priority_PRIORITY_P1 {
			urgent++
		}
	}
	if urgent > 0 {
		part += fmt.Sprintf(", %d of them p0 or p1", urgent)
	}
	return part
}

// projectsDeliveringTo lists the slugs of the projects whose vcs_url is one
// of remotes.
func projectsDeliveringTo(ctx context.Context, list func(context.Context, *skiftv1.ListProjectsRequest) (*skiftv1.ListProjectsResponse, error), remotes []string) ([]string, error) {
	want := map[string]bool{}
	for _, r := range remotes {
		if key := remoteKey(r); key != "" {
			want[key] = true
		}
	}
	var out []string
	seen := map[string]bool{}
	token := ""
	for range projectListPages {
		res, err := list(ctx, &skiftv1.ListProjectsRequest{PageToken: token})
		if err != nil {
			return nil, err
		}
		for _, p := range res.GetProjects() {
			if seen[p.GetId()] {
				continue
			}
			seen[p.GetId()] = true
			if key := remoteKey(p.GetVcsUrl()); key != "" && want[key] {
				out = append(out, p.GetSlug())
			}
		}
		if res.GetNextPageToken() == "" || res.GetNextPageToken() == token {
			break
		}
		token = res.GetNextPageToken()
	}
	return out, nil
}

// gitRemotes lists the URLs of every remote of the checkout at dir: none,
// without error, when dir is not a checkout or git is not installed.
func gitRemotes(ctx context.Context, dir string) ([]string, error) {
	if dir == "" {
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, "git", "-C", dir, "config", "--get-regexp", `^remote\..*\.url$`).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	var urls []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if _, value, ok := strings.Cut(sc.Text(), " "); ok {
			urls = append(urls, strings.TrimSpace(value))
		}
	}
	return urls, sc.Err()
}

// remoteKey reduces a git remote or clone URL to host and path, so the
// spellings of one repository compare equal: https or ssh, scp-like
// user@host:path, with or without a trailing .git or slash, and a host in
// any case. It is empty for anything without a host, such as a local path.
func remoteKey(raw string) string {
	raw = strings.TrimSpace(raw)
	var host, path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		host, path = u.Hostname(), u.Path
	} else if at, rest, ok := strings.Cut(raw, ":"); ok && !strings.Contains(at, "/") {
		// scp-like syntax, user@host:path; git reads it so only when no
		// slash comes before the first colon.
		if _, h, ok := strings.Cut(at, "@"); ok {
			at = h
		}
		host, path = at, rest
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || path == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + path
}
