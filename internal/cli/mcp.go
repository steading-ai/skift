package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	skiftv1 "github.com/steading-ai/skift/gen/skift/v1"
	"github.com/steading-ai/skift/internal/client"
	"github.com/steading-ai/skift/internal/logging"
	"github.com/steading-ai/skift/internal/mcptools"
	"github.com/steading-ai/skift/internal/version"
)

// skift mcp is the CLI's client wrapped for a harness: an MCP server on stdio
// whose tools are the commands, taking the same references and sending the
// same requests. The protocol is JSON-RPC 2.0, one message per line, as
// the MCP stdio transport specifies:
// https://modelcontextprotocol.io/specification/2025-06-18/basic/transports
//
// What the wrapper adds is a lease lifetime bound to the process. A claim
// made through a tool is heartbeated in the background for as long as the
// server runs, and every lease still held when stdin closes or SIGTERM
// arrives is released with a reason. A process killed outright releases
// nothing, and the server's expiry returns its node to the ready set.

// mcpProtocolVersion is the newest protocol revision this server speaks.
// A client asking for an older one it also speaks gets that one back.
const mcpProtocolVersion = "2025-06-18"

var mcpProtocolVersions = []string{mcpProtocolVersion, "2025-03-26", "2024-11-05"}

// mcpShutdownTimeout bounds the releases made on the way out. A service
// that does not answer by then is left to expire the leases.
const mcpShutdownTimeout = 10 * time.Second

// mcpMinHeartbeat is the floor on the interval between heartbeats, so a
// lease with a tiny TTL does not turn into a busy loop.
const mcpMinHeartbeat = 200 * time.Millisecond

// JSON-RPC 2.0 error codes.
const (
	jsonrpcParseError     = -32700
	jsonrpcInvalidRequest = -32600
	jsonrpcMethodNotFound = -32601
	jsonrpcInvalidParams  = -32602
	jsonrpcInternalError  = -32603
)

type jsonrpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonrpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *jsonrpcError) Error() string { return e.Message }

func rpcError(code int, format string, args ...any) *jsonrpcError {
	return &jsonrpcError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// The MCP messages the server exchanges. Only the fields it reads or
// writes are modelled.

type mcpInitializeParams struct {
	ProtocolVersion string `json:"protocolVersion"`
	ClientInfo      struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"clientInfo"`
}

type mcpInitializeResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	Capabilities    mcpCapabilities `json:"capabilities"`
	ServerInfo      mcpServerInfo   `json:"serverInfo"`
	Instructions    string          `json:"instructions,omitempty"`
}

type mcpCapabilities struct {
	Tools struct {
		ListChanged bool `json:"listChanged"`
	} `json:"tools"`
}

type mcpServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type mcpToolInfo struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpCallParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

// mcpTool is one tool: its advertisement and the call behind it. call
// returns the wire response the tool relays, or an error the model reads.
type mcpTool struct {
	name        string
	description string
	schema      map[string]any
	invoke      func(ctx context.Context, args json.RawMessage) mcptools.Result
}

// leaseHold is a lease this process claimed and keeps alive.
type leaseHold struct {
	id string
	// ref is the held node's reference, which is how a patch response
	// names the nodes it touched.
	ref string
	// title is the held node's title when it was claimed, for the
	// session tool to name the work as well as the reference.
	title string
	// nodeID and projectID are the held node's ids, which is how events
	// name it.
	nodeID, projectID string
	// stop ends the heartbeat loop.
	stop context.CancelFunc
}

// mcpServer is one skift mcp process: the client, the tools over it, and the
// leases it holds.
type mcpServer struct {
	app *app
	log *slog.Logger

	// unconfigured is why the client could not be built, when it could
	// not. The server still answers, and every tool reports this.
	unconfigured error

	in  io.Reader
	out io.Writer
	// outMu serialises responses; tool calls run concurrently.
	outMu sync.Mutex

	toolsMu sync.RWMutex
	tools   []*mcpTool

	// sessionRef is minted here, once per process, because the harness
	// never tells the server its own session id. Every lease this process
	// claims carries it, so the leases of one session are queryable
	// together. See the Placement and resume section of
	// docs/domain-model.md.
	sessionRef string
	// harness is what the client called itself at initialize, recorded on
	// each lease.
	harness string
	// agentRef is where the attempts run: this host, unless a claim says
	// otherwise.
	agentRef string

	// calls counts in-flight requests, drained before shutdown releases.
	calls sync.WaitGroup

	holdMu sync.Mutex
	held   map[string]*leaseHold
	// watch follows the change stream for the held nodes; nil without a
	// service to follow.
	watch *watcher
	// heartbeats counts running heartbeat loops.
	heartbeats sync.WaitGroup
}

func (a *app) mcpCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Serve the CLI as an MCP server over stdio",
		Long: `Serve skift to a harness such as Claude Code as an MCP server on stdin and
stdout. Each tool is one CLI command: same node references, same requests,
same responses as JSON.

The transport is the CLI's: the unix socket by default, or the tailnet or
HTTPS address given with --address, $` + client.EnvAddress + `, or the config
file, so a laptop session reaches a service on another machine.

A lease claimed through a tool lives as long as this process. It is renewed
in the background, and released with a reason when stdin closes or SIGTERM
arrives. A process killed outright leaves its leases to expire on the
server, which returns their nodes to the ready set.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.runMCP(cmd)
		},
	}
}

func (a *app) runMCP(cmd *cobra.Command) error {
	// A configuration that does not load still gets a server: a harness
	// shows a server that exits at once as failed, with nothing the agent
	// can read, whereas a tool that answers with the error and the way to
	// diagnose it is something the agent can act on. The client itself
	// dials lazily, so an unreachable service surfaces per call either way.
	_, err := a.connect()
	ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	return a.newMCPServer(cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(), err).serve(ctx)
}

func (a *app) newMCPServer(in io.Reader, out, diag io.Writer, unconfigured error) *mcpServer {
	hostname, _ := os.Hostname()
	s := &mcpServer{
		app:          a,
		unconfigured: unconfigured,
		log:          logging.New(diag, slog.LevelInfo),
		in:           in,
		out:          out,
		sessionRef:   client.NewRequestID(),
		harness:      "mcp",
		agentRef:     hostname,
		held:         map[string]*leaseHold{},
	}
	if a.client != nil {
		s.watch = newWatcher(a.client.Events, a.client.Graph, s.heldLeases, s.log)
	}
	s.tools = s.toolset()
	return s
}

// serve runs until stdin closes or ctx is cancelled, then releases every
// lease still held.
func (s *mcpServer) serve(ctx context.Context) error {
	if s.unconfigured != nil {
		s.log.Error("skift mcp starting without a service: every tool will report the configuration error", "version", version.String(), "error", s.unconfigured)
	} else {
		s.log.Info("skift mcp starting", "version", version.String(), "session_ref", s.sessionRef, "transport", s.app.client.Transport(), "target", s.app.client.Target())
	}

	// In-flight calls share a context that ends with the session, so a
	// waiting claim stops when the harness goes away.
	callCtx, cancelCalls := context.WithCancel(ctx)
	defer cancelCalls()

	lines := make(chan []byte)
	readErr := make(chan error, 1)
	go func() {
		r := bufio.NewReader(s.in)
		for {
			line, err := r.ReadBytes('\n')
			if len(strings.TrimSpace(string(line))) > 0 {
				lines <- line
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()

	how := ""
loop:
	for {
		select {
		case <-ctx.Done():
			how = "signal received"
			break loop
		case err := <-readErr:
			how = "stdin closed"
			if !errors.Is(err, io.EOF) {
				s.log.Error("read stdin", "error", err)
			}
			break loop
		case line := <-lines:
			s.dispatch(callCtx, line)
		}
	}

	s.log.Info("skift mcp shutting down", "cause", how)
	cancelCalls()
	s.calls.Wait()
	s.releaseAll("skift mcp: session ended before the node was completed (" + how + ")")
	return nil
}

// dispatch parses one line and answers it. Requests run concurrently so
// that a claim waiting for work does not stall a search.
func (s *mcpServer) dispatch(ctx context.Context, line []byte) {
	var req jsonrpcRequest
	if err := json.Unmarshal(line, &req); err != nil {
		s.reply(nil, nil, rpcError(jsonrpcParseError, "parse error: %v", err))
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		s.reply(req.ID, nil, rpcError(jsonrpcInvalidRequest, "invalid request: jsonrpc must be \"2.0\" and method must be set"))
		return
	}
	// A notification carries no id and gets no reply.
	if len(req.ID) == 0 || string(req.ID) == "null" {
		return
	}
	s.calls.Add(1)
	go func() {
		defer s.calls.Done()
		result, err := s.handle(ctx, req)
		s.reply(req.ID, result, err)
	}()
}

// reply writes one response. A nil id answers a message that could not be
// parsed, which JSON-RPC requires to carry a null id.
func (s *mcpServer) reply(id json.RawMessage, result any, err *jsonrpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	res := jsonrpcResponse{JSONRPC: "2.0", ID: id, Result: result, Error: err}
	raw, marshalErr := json.Marshal(res)
	if marshalErr != nil {
		raw, _ = json.Marshal(jsonrpcResponse{JSONRPC: "2.0", ID: id, Error: rpcError(jsonrpcInternalError, "encode response: %v", marshalErr)})
	}
	s.outMu.Lock()
	defer s.outMu.Unlock()
	if _, err := s.out.Write(append(raw, '\n')); err != nil {
		s.log.Error("write stdout", "error", err)
	}
}

func (s *mcpServer) handle(ctx context.Context, req jsonrpcRequest) (any, *jsonrpcError) {
	switch req.Method {
	case "initialize":
		return s.initialize(ctx, req.Params)
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		tools := s.toolSnapshot()
		infos := make([]mcpToolInfo, 0, len(tools))
		for _, t := range tools {
			infos = append(infos, mcpToolInfo{Name: t.name, Description: t.description, InputSchema: t.schema})
		}
		return map[string]any{"tools": infos}, nil
	case "tools/call":
		var params mcpCallParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return nil, rpcError(jsonrpcInvalidParams, "tools/call: %v", err)
		}
		for _, t := range s.toolSnapshot() {
			if t.name == params.Name {
				return s.callTool(ctx, t, params.Arguments), nil
			}
		}
		return nil, rpcError(jsonrpcInvalidParams, "unknown tool %q; call tools/list for the tools this server offers", params.Name)
	default:
		return nil, rpcError(jsonrpcMethodNotFound, "method %q is not supported", req.Method)
	}
}

// toolSnapshot returns an immutable inventory without holding a lock during calls.
func (s *mcpServer) toolSnapshot() []*mcpTool {
	s.toolsMu.RLock()
	defer s.toolsMu.RUnlock()
	return s.tools
}

func (s *mcpServer) initialize(ctx context.Context, raw json.RawMessage) (any, *jsonrpcError) {
	var params mcpInitializeParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, rpcError(jsonrpcInvalidParams, "initialize: %v", err)
		}
	}
	if name := strings.TrimSpace(params.ClientInfo.Name); name != "" {
		s.toolsMu.Lock()
		s.harness = name
		s.tools = s.toolset()
		s.toolsMu.Unlock()
	}
	protocol := mcpProtocolVersion
	for _, v := range mcpProtocolVersions {
		if v == params.ProtocolVersion {
			protocol = v
		}
	}
	projects, _ := s.app.currentProjects()
	project := strings.Join(projects, ", ")
	if project == "" {
		project = "(none: call project_list for the slugs you may read, then qualify references as slug#7 or pass projects)"
	}
	instructions := ""
	if s.unconfigured != nil {
		instructions = s.unconfiguredText() + "\n\n"
	}
	return mcpInitializeResult{
		ProtocolVersion: protocol,
		ServerInfo:      mcpServerInfo{Name: "skift", Version: version.String()},
		Instructions: instructions + fmt.Sprintf(`Skift is a graph of work: a node is ready when its dependencies are done.
Current project: %s. Session: %s.

Claim a node, read its inputs, do the work, complete it. Leases claimed here
renew themselves and are released if this session ends. Node references are
#7 in the current project, slug#7, or org/slug#7.

Priority is p0 to p4, p2 the default, and only orders the ready set. A hold
parks work; only a user may place or release one. kind is a free string,
conventionally task (the default), bug, spike or chore.`, project, s.sessionRef) + s.traitsText(ctx, projects),
	}, nil
}

// traitsLookup bounds how long initialize waits on the service for the
// current projects' traits; the handshake does not wait longer than that
// for something it can leave out.
const traitsLookup = 3 * time.Second

// traitsText names the traits of each current project, one line each, so
// a session knows what its entries mean before it writes one. It is empty
// when there are none, or when the service does not answer in time.
func (s *mcpServer) traitsText(ctx context.Context, projects []string) string {
	if s.app.client == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, traitsLookup)
	defer cancel()
	var b strings.Builder
	for _, project := range projects {
		res, err := s.app.client.Graph.GetProject(ctx, &skiftv1.GetProjectRequest{Project: project})
		if err != nil {
			s.log.Warn("instructions leave out the project's traits", "project", project, "error", err)
			continue
		}
		for _, t := range res.GetProject().GetTraits() {
			fmt.Fprintf(&b, "\n- %s: %s", t.GetNamespace(), t.GetSummary())
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return "\n\nTraits, the namespaces of entries the project declares (project_show has each guide and schema):" + b.String()
}

// unconfiguredText is what the model reads when the server has no
// service: the error, and the command that says how to fix it.
func (s *mcpServer) unconfiguredText() string {
	return fmt.Sprintf("skift mcp is running but cannot reach a skift service, because its configuration does not load: %v. "+
		"Run skift doctor in a shell on this machine: it reports what is wrong and how to fix it. "+
		"Then restart this MCP server.", s.unconfigured)
}

// callTool runs one tool. Every failure, whether a bad argument or the
// service's answer, is a tool error the model reads and acts on.
func (s *mcpServer) callTool(ctx context.Context, t *mcpTool, args json.RawMessage) mcpCallResult {
	result := t.invoke(ctx, args)
	content := make([]mcpContent, 0, len(result.Content))
	for _, c := range result.Content {
		content = append(content, mcpContent{Type: c.Type, Text: c.Text})
	}
	return mcpCallResult{Content: content, IsError: result.IsError}
}

// toolErrorText retains CLI configuration error classification while sharing rendering.
func toolErrorText(tool string, err error) string {
	e := ToError(err)
	return mcptools.ErrorText(tool, &mcptools.Error{Code: e.Code, Message: e.Message, Details: e.Details})
}

// Lease lifetime.

// hold records a lease claimed on node and starts renewing it.
func (s *mcpServer) hold(lease *skiftv1.Lease, node *skiftv1.Node) {
	ctx, stop := context.WithCancel(context.Background())
	h := &leaseHold{
		id: lease.GetId(), ref: node.GetReference(), title: node.GetTitle(),
		nodeID: node.GetId(), projectID: node.GetProjectId(), stop: stop,
	}
	s.holdMu.Lock()
	if _, exists := s.held[h.id]; exists {
		s.holdMu.Unlock()
		stop()
		return
	}
	s.held[h.id] = h
	s.holdMu.Unlock()
	s.watch.changed()
	s.heartbeats.Add(1)
	go func() {
		defer s.heartbeats.Done()
		s.keepAlive(ctx, h, lease.GetExpiresAt().AsTime())
	}()
}

// forget stops renewing a lease. It is called when this process ends the
// lease itself, and when the server reports it gone.
func (s *mcpServer) forget(id string) {
	s.holdMu.Lock()
	h, ok := s.held[id]
	delete(s.held, id)
	s.holdMu.Unlock()
	if ok {
		h.stop()
		s.watch.changed()
	}
}

// heldLeases lists the leases this process holds.
func (s *mcpServer) heldLeases() []*leaseHold {
	s.holdMu.Lock()
	defer s.holdMu.Unlock()
	out := make([]*leaseHold, 0, len(s.held))
	for _, h := range s.held {
		out = append(out, h)
	}
	return out
}

// keepAlive heartbeats a lease at a third of its remaining life until
// stopped or until the server says the lease is no longer live.
func (s *mcpServer) keepAlive(ctx context.Context, h *leaseHold, expiresAt time.Time) {
	for {
		wait := max(time.Until(expiresAt)/3, mcpMinHeartbeat)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		res, err := s.app.client.Work.Heartbeat(ctx, &skiftv1.HeartbeatRequest{
			RequestId: client.NewRequestID(), LeaseId: h.id,
		})
		switch {
		case err == nil:
			expiresAt = res.GetLease().GetExpiresAt().AsTime()
		case ctx.Err() != nil:
			return
		case connect.CodeOf(err) == connect.CodeFailedPrecondition || connect.CodeOf(err) == connect.CodeNotFound:
			s.log.Warn("lease is no longer live; no longer renewing it", "lease_id", h.id, "error", err)
			s.forget(h.id)
			return
		default:
			// Transient: try again at the next interval, which is now
			// shorter as expiry approaches.
			s.log.Warn("heartbeat failed", "lease_id", h.id, "error", err)
		}
	}
}

// releaseAll releases every held lease as a crash: the attempt ended
// without completing its node, and an orchestrator reading the reason
// should treat it as one to retry.
func (s *mcpServer) releaseAll(detail string) {
	s.watch.close()
	held := s.heldLeases()
	for _, h := range held {
		s.forget(h.id)
	}
	s.heartbeats.Wait()
	s.watch.wait()
	if len(held) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), mcpShutdownTimeout)
	defer cancel()
	for _, h := range held {
		_, err := s.app.client.Work.Release(ctx, &skiftv1.ReleaseRequest{
			RequestId: client.NewRequestID(), LeaseId: h.id,
			Reason: skiftv1.ReleaseReason_RELEASE_REASON_CRASH, Detail: detail,
		})
		if err != nil {
			s.log.Error("release lease on shutdown; it will expire instead", "lease_id", h.id, "error", err)
			continue
		}
		s.log.Info("released lease on shutdown", "lease_id", h.id)
	}
}
