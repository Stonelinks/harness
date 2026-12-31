package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	acp "github.com/coder/acp-go-sdk"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

// ServedIDs lists the installed harnesses with a local ACP adapter.
func servedIDs(r *harness.Registry) []string {
	var ids []string
	ready := r.InstalledIDs()
	for _, a := range r.Agents {
		ready = append(ready, a.ID)
	}
	for _, id := range ready {
		if _, _, err := harness.ACPCommand(id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

type daemon struct {
	pb.UnimplementedDelegationServer
	addr     string
	local    harness.Local
	health   *health.Server
	draining chan struct{}
	mu       sync.Mutex // couples admission and the transition to draining
	active   int
	idle     *os.File // shared by all active turns on the managed local daemon
	turns    sync.WaitGroup
	recalls  sync.Map // history ID of a running turn -> recallFunc that asks its caller
}

type recallFunc func(ctx context.Context, query string) (string, error)

// Recall serves an agent's recall tool from the memory of whoever delegated its turn.
func (d *daemon) Recall(ctx context.Context, req *pb.RecallRequest) (*pb.RecallReply, error) {
	ask, ok := d.recalls.Load(req.Session)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no running turn %s to recall for", req.Session)
	}
	text, err := ask.(recallFunc)(ctx, req.Query)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &pb.RecallReply{Text: text}, nil
}

// ListenAndServe offers the registry's installed providers on one gRPC listener.
func ListenAndServe(ctx context.Context, drain <-chan struct{}, listen string, reg *harness.Registry, ready func(string, []string)) error {
	ids := servedIDs(reg)
	return serve(ctx, drain, listen, harness.Local{}, reg.IDs(), ids, func(addr string) { ready(addr, ids) })
}

// Under the deployment lock, a missing PID alone cannot prove the socket is stale.
func removeStaleSocket(path string) error {
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if before.Mode()&os.ModeSocket == 0 {
		return errors.New("expected a Unix socket")
	}
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return syscall.EADDRINUSE
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return err
	}
	after, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) {
		return errors.New("daemon socket changed during readiness check")
	}
	return os.Remove(path)
}

func serve(ctx context.Context, drain <-chan struct{}, listen string, local harness.Local, known, offered []string, ready func(string)) error {
	network, at := "tcp", listen
	if path, ok := strings.CutPrefix(listen, "unix:"); ok {
		network, at = "unix", path
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		if err := removeStaleSocket(path); err != nil {
			return err
		}
	}
	l, err := net.Listen(network, at)
	if err != nil {
		return err
	}
	addr := l.Addr().String()
	if network == "unix" {
		if err := os.Chmod(at, 0o600); err != nil {
			_ = l.Close()
			return err
		}
		addr = listen
	}
	d := &daemon{addr: addr, local: local, health: health.NewServer(), draining: make(chan struct{})}
	for _, id := range known {
		d.health.SetServingStatus("harness/"+id, healthpb.HealthCheckResponse_NOT_SERVING)
	}
	for _, id := range offered {
		d.health.SetServingStatus("harness/"+id, healthpb.HealthCheckResponse_SERVING)
	}
	if len(offered) == 0 {
		d.health.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	}
	watches, endWatches := context.WithCancel(context.Background())
	defer endWatches()
	server := newServer()
	healthpb.RegisterHealthServer(server, &daemonHealth{Server: d.health, closing: watches})
	pb.RegisterDelegationServer(server, d)
	done := make(chan error, 1)
	go func() { done <- server.Serve(l) }()
	ready(d.addr)
	force := context.AfterFunc(ctx, server.Stop)
	defer force()
	select {
	case err := <-done:
		server.Stop()
		return err
	case <-ctx.Done():
		server.Stop()
	case <-drain:
		d.mu.Lock()
		d.health.Shutdown()
		close(d.draining)
		d.mu.Unlock()
		d.turns.Wait()
		endWatches()
		server.GracefulStop()
	}
	return <-done
}

// A health watch can outlive every turn. End watches after the last admitted
// turn so GracefulStop can flush its final response and close the listener.
type daemonHealth struct {
	*health.Server
	closing context.Context
}
type healthWatch struct {
	healthpb.Health_WatchServer
	ctx  context.Context
	last healthpb.HealthCheckResponse_ServingStatus
}

func (w healthWatch) Context() context.Context { return w.ctx }
func (w *healthWatch) Send(resp *healthpb.HealthCheckResponse) error {
	w.last = resp.Status
	return w.Health_WatchServer.Send(resp)
}
func (h *daemonHealth) Watch(req *healthpb.HealthCheckRequest, stream healthpb.Health_WatchServer) error {
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()
	stop := context.AfterFunc(h.closing, cancel)
	defer stop()
	w := &healthWatch{Health_WatchServer: stream, ctx: ctx}
	err := h.Server.Watch(req, w)
	if h.closing.Err() == nil || stream.Context().Err() != nil {
		return err
	}
	// An idle daemon may finish draining before the health service sends its queued status.
	if final, err := h.Check(stream.Context(), req); err == nil && final.Status != w.last {
		return stream.Send(final)
	}
	return nil
}

func (d *daemon) admit(ctx context.Context, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	check, err := d.health.Check(ctx, &healthpb.HealthCheckRequest{Service: "harness/" + id})
	if err != nil || check.Status != healthpb.HealthCheckResponse_SERVING {
		return status.Errorf(codes.Unavailable, "harness serve is not accepting turns for %s", id)
	}
	// Children share their parent's lock even when an upgrader is waiting.
	// Never wait under mu for an upgrader that already started draining us.
	if d.active == 0 && d.addr == localAddr() {
		if err := os.MkdirAll(stateDir(), 0o700); err != nil {
			return status.Errorf(codes.Unavailable, "create daemon state: %v", err)
		}
		f, err := os.OpenFile(filepath.Join(stateDir(), "serve.idle"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return status.Errorf(codes.Unavailable, "open daemon lock: %v", err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			return status.Errorf(codes.Unavailable, "acquire daemon lock: %v", err)
		}
		d.idle = f
	}
	d.active++
	d.turns.Add(1)
	return nil
}

func (d *daemon) release() {
	d.mu.Lock()
	d.active--
	if d.active == 0 && d.idle != nil {
		_ = d.idle.Close()
		d.idle = nil
	}
	d.mu.Unlock()
	d.turns.Done()
}

func (d *daemon) Run(stream pb.Delegation_RunServer) error {
	ctx, cancel := context.WithCancelCause(stream.Context())
	defer cancel(nil)
	requests := make(chan *pb.RunRequest)
	// Recall and form answers arrive between permission decisions, in any order.
	var answering sync.Mutex
	answers := map[uint64]chan *pb.RecallAnswer{}
	forms := map[uint64]chan acp.CreateElicitationResponse{}
	go func() {
		for {
			req, err := stream.Recv()
			if err != nil {
				cancel(err)
				return
			}
			if a := req.GetRecalled(); a != nil {
				answering.Lock()
				waiter := answers[a.Id]
				delete(answers, a.Id)
				answering.Unlock()
				if waiter != nil {
					waiter <- a
				}
				continue
			}
			if a := req.GetElicited(); a != nil {
				answering.Lock()
				waiter := forms[a.Id]
				delete(forms, a.Id)
				answering.Unlock()
				var reply acp.CreateElicitationResponse
				if waiter == nil || json.Unmarshal(a.AcpResponse, &reply) != nil || !harness.ValidElicitationResponse(reply) {
					cancel(status.Error(codes.InvalidArgument, "unexpected form answer"))
					return
				}
				waiter <- reply
				continue
			}
			select {
			case requests <- req:
			case <-ctx.Done():
				return
			}
		}
	}()
	var start *pb.Start
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-d.draining:
		return status.Error(codes.Unavailable, "harness serve is draining")
	case req := <-requests:
		start = req.GetStart()
	}
	session := start.GetSession()
	if session == nil || uuid.Validate(session.Id) != nil || session.Provider == "" {
		return status.Error(codes.InvalidArgument, "expected a start record with a history ID and provider")
	}
	if session.Chrome && (session.Host != "" || session.Provider != harness.Claude) {
		return status.Error(codes.InvalidArgument, "chrome is only supported for local Claude sessions")
	}
	tools := map[string]harness.Server{}
	if len(start.ProjectManifest) != 0 {
		if session.Host != "" || !strings.HasPrefix(d.addr, "unix:") {
			return status.Error(codes.InvalidArgument, "project manifests require a local Unix socket")
		}
		m, err := ParseManifest(start.ProjectManifest)
		if err != nil || len(m.Servers) == 0 {
			return status.Error(codes.InvalidArgument, "invalid project manifest")
		}
		tools = m.Servers
	}
	if start.Depth >= maxDelegateDepth {
		return status.Errorf(codes.FailedPrecondition, "delegation is already %d harnesses deep", start.Depth)
	}
	if err := d.admit(ctx, session.Provider); err != nil {
		return err
	}
	defer d.release()

	var writing sync.Mutex
	send := func(msg *pb.RunResponse) error {
		writing.Lock()
		defer writing.Unlock()
		return stream.Send(msg)
	}
	// ACP permits concurrent permission requests. Offer them to the caller one
	// at a time and accept only the decision for the current request.
	var asking sync.Mutex
	var next uint64
	permission := func(_ context.Context, p acp.RequestPermissionRequest) acp.RequestPermissionOutcome {
		asking.Lock()
		defer asking.Unlock()
		deny := acp.NewRequestPermissionOutcomeCancelled()
		if ctx.Err() != nil {
			return deny
		}
		raw, err := json.Marshal(p)
		if err != nil {
			cancel(err)
			return deny
		}
		next++
		q := &pb.PermissionRequest{Id: next, Command: harness.PermissionCommand(p), AcpRequest: raw}
		err = send(&pb.RunResponse{Value: &pb.RunResponse_Permission{Permission: q}})
		if err != nil {
			cancel(err)
			return deny
		}
		select {
		case <-ctx.Done():
			return deny
		case req := <-requests:
			decision := req.GetDecision()
			if decision == nil || decision.Id != next {
				cancel(status.Error(codes.InvalidArgument, "unexpected permission decision"))
				return deny
			}
			if decision.Cancel {
				return deny
			}
			return harness.PermissionOutcome(decision.Allow, p)
		}
	}
	elicit := noResponder
	if start.Elicitation {
		var nextForm uint64
		elicit = func(asker context.Context, raw json.RawMessage) acp.CreateElicitationResponse {
			waiter := make(chan acp.CreateElicitationResponse, 1)
			answering.Lock()
			nextForm++
			q := &pb.ElicitationRequest{Id: nextForm, AcpRequest: raw}
			forms[q.Id] = waiter
			answering.Unlock()
			if err := send(&pb.RunResponse{Value: &pb.RunResponse_Elicitation{Elicitation: q}}); err != nil {
				cancel(err)
			}
			select {
			case reply := <-waiter:
				return reply
			case <-ctx.Done():
			case <-asker.Done():
			}
			return acp.CreateElicitationResponse{Cancel: &acp.CreateElicitationCancel{Action: "cancel"}}
		}
	}
	var recallID uint64
	d.recalls.Store(session.Id, recallFunc(func(asker context.Context, query string) (string, error) {
		waiter := make(chan *pb.RecallAnswer, 1)
		answering.Lock()
		recallID++
		id := recallID
		answers[id] = waiter
		answering.Unlock()
		defer func() {
			answering.Lock()
			delete(answers, id)
			answering.Unlock()
		}()
		if err := send(&pb.RunResponse{Value: &pb.RunResponse_Recall{Recall: &pb.RecallQuery{Id: id, Query: query}}}); err != nil {
			return "", err
		}
		select {
		case a := <-waiter:
			if a.Error != nil {
				return "", errors.New(*a.Error)
			}
			return a.Text, nil
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case <-asker.Done():
			return "", asker.Err()
		}
	}))
	defer d.recalls.Delete(session.Id)
	local := d.local
	env := local.Env
	if env == nil {
		env = os.Environ()
	}
	// Both the project manifest and history are selected per turn.
	env = slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return strings.HasPrefix(kv, HistoryEnv+"=") || strings.HasPrefix(kv, ProjectManifestEnv+"=")
	})
	// The agent's own harness commands and its recall tool find this turn
	// through the environment. A provider may start MCP servers without it.
	route := map[string]string{GRPCAddrEnv: d.addr, recallTurnEnv: session.Id}
	if start.NoHistory {
		route[HistoryEnv] = "off"
		env = append(env, HistoryEnv+"=off")
	}
	local.Env = slices.Concat(env, []string{fmt.Sprintf("%s=%d", delegateDepthEnv, start.Depth+1), GRPCAddrEnv + "=" + d.addr, recallTurnEnv + "=" + session.Id})
	// A delegated agent hands work on with the harness CLI, as before, not a
	// second delegate tool.
	if self, err := os.Executable(); err == nil {
		tools["harness"] = harness.Server{Command: self, Args: []string{"mcp", "--no-delegate"}, Env: route}
	}
	req := harness.ACPRequest{
		Via: local, Chrome: session.Chrome, MCP: tools, SystemPrompt: start.SystemPrompt,
		RequestPermission: permission, RequestElicitationRaw: elicit,
	}
	stop, err := driveACP(ctx, start, req, func(u *pb.Update) error {
		return send(&pb.RunResponse{Value: &pb.RunResponse_Update{Update: u}})
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return status.FromContextError(err).Err()
		}
		return err
	}
	return send(&pb.RunResponse{Value: &pb.RunResponse_StopReason{StopReason: string(stop)}})
}

func newServer() *grpc.Server {
	return grpc.NewServer(grpc.WaitForHandlers(true),
		grpc.MaxRecvMsgSize(maxRecordSize), grpc.MaxSendMsgSize(maxRecordSize),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 15 * time.Second, Timeout: 15 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second}))
}
