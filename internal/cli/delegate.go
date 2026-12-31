package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	acp "github.com/coder/acp-go-sdk"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
)

const (
	// DefaultGRPCAddr is where a daemon run in the foreground listens.
	DefaultGRPCAddr = "127.0.0.1:4222"
	// GRPCAddrEnv names a daemon to use as it is, in place of the one harness
	// keeps running on this machine.
	GRPCAddrEnv = "HARNESS_GRPC_ADDR"
	sessionEnv  = "HARNESS_SESSION_ID"
	// A turn ID recalls through the daemon. A native helper appends @/socket
	// so a nested delegation replaces the whole route with its own turn ID.
	recallTurnEnv    = "HARNESS_RECALL_TURN"
	delegateDepthEnv = "HARNESS_DELEGATE_DEPTH"
	maxDelegateDepth = 3
	// An update can contain the original ACP notification (up to 10 MiB)
	// as well as its searchable transcript records.
	maxRecordSize = 64 << 20
)

func grpcAddr() string { return cmp.Or(os.Getenv(GRPCAddrEnv), localAddr()) }
func dialDaemon(addr string) (*grpc.ClientConn, error) {
	target := "passthrough:///" + addr
	if strings.HasPrefix(addr, "unix:") {
		target = addr
	}
	return grpc.NewClient(target,
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(), grpc.WithDisableRetry(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxRecordSize), grpc.MaxCallSendMsgSize(maxRecordSize)),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 15 * time.Second, Timeout: 15 * time.Second}))
}

// Delegate runs one turn of a new conversation through the named daemon, or
// HARNESS_GRPC_ADDR when addr is empty. host is the ssh destination that
// daemon runs on, empty for this machine. Records, permission decisions and
// streamed output belong to the caller. The returned ID names the
// conversation for Continue.
func Delegate(ctx context.Context, addr, host string, res harness.Resolution, dir, prompt string, yolo, chrome bool, systemPrompt string, observe func(*pb.Update)) (string, harness.ACPReply, error) {
	return DelegateWithTitle(ctx, addr, host, res, dir, prompt, yolo, chrome, systemPrompt, "", observe)
}

// DelegateWithTitle is Delegate with a label for the conversation. An empty
// title derives one.
func DelegateWithTitle(ctx context.Context, addr, host string, res harness.Resolution, dir, prompt string, yolo, chrome bool, systemPrompt, title string, observe func(*pb.Update)) (string, harness.ACPReply, error) {
	start := newTurn(res, dir, prompt, yolo)
	if err := setTitle(start.Session, title); err != nil {
		return "", harness.ACPReply{}, err
	}
	start.Session.Host = host
	start.Session.Chrome = chrome
	start.SystemPrompt = systemPrompt
	if parent, err := uuid.Parse(os.Getenv(sessionEnv)); err == nil && parent != uuid.Nil {
		id := parent.String()
		start.Session.ParentSessionId = &id
	}
	reply, err := delegateTurn(ctx, addr, start, false, observe)
	if start.NoHistory { // nothing was saved to continue
		return "", reply, err
	}
	return start.Session.Id, reply, err
}

// Continue runs another turn of a conversation from SavedSession, through the
// daemon on the machine it lives on.
func Continue(ctx context.Context, addr string, session *pb.Session, prompt, systemPrompt string, observe func(*pb.Update)) (harness.ACPReply, error) {
	return delegateTurn(ctx, addr, &pb.Start{Session: session, Prompt: prompt, SystemPrompt: systemPrompt}, true, observe)
}

func delegateTurn(ctx context.Context, addr string, start *pb.Start, resumed bool, observe func(*pb.Update)) (harness.ACPReply, error) {
	depth, err := strconv.ParseUint(cmp.Or(os.Getenv(delegateDepthEnv), "0"), 10, 32)
	if err != nil {
		return harness.ACPReply{}, fmt.Errorf("delegation depth: %w", err)
	}
	start.Depth = uint32(depth)
	start.NoHistory = FromEnv().History == ""
	addr = cmp.Or(addr, grpcAddr())
	m, err := ProjectManifest()
	if err != nil {
		return harness.ACPReply{}, err
	}
	turn, policy := m.bindTurn()
	if len(turn.Servers) != 0 {
		if start.Session.Host != "" || !strings.HasPrefix(addr, "unix:") {
			return harness.ACPReply{}, errors.New("project manifests require a local Unix socket")
		}
		start.ProjectManifest, err = json.Marshal(turn)
		if err != nil {
			return harness.ACPReply{}, err
		}
	}
	if policy != nil {
		start.Session.Yolo = false
	}
	yolo := start.Session.Yolo
	return recordTurn(ctx, start, resumed, observe, func(emit emitUpdate) (acp.StopReason, error) {
		return remoteTurn(ctx, addr, start, func(string) bool { return yolo }, policy, emit)
	})
}

func remoteTurn(ctx context.Context, addr string, start *pb.Start, approve func(string) bool, policy *boundPolicy, emit emitUpdate) (acp.StopReason, error) {
	conn, err := dialDaemon(addr)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	var forms sync.WaitGroup
	defer forms.Wait()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stream, err := pb.NewDelegationClient(conn).Run(ctx)
	if err != nil {
		return "", fmt.Errorf("harness serve at %s: %w", addr, err)
	}
	ask := elicitationHandler(ctx)
	start.Elicitation = ask != nil
	var writing sync.Mutex
	send := func(req *pb.RunRequest) error {
		writing.Lock()
		defer writing.Unlock()
		err := stream.Send(req)
		if errors.Is(err, io.EOF) { // Recv supplies the final status.
			return nil
		}
		return err
	}
	if err := send(&pb.RunRequest{Value: &pb.RunRequest_Start{Start: start}}); err != nil {
		return "", err
	}
	seen := map[uint64]bool{}
	native := start.GetSession().GetNative()
	denied, answered := false, false
	for {
		response, err := stream.Recv()
		if err != nil {
			if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, ctx.Err()) {
				return "", cause
			}
			return "", fmt.Errorf("harness serve at %s: %w", addr, err)
		}
		switch v := response.Value.(type) {
		case *pb.RunResponse_Update:
			if v.Update.Native != "" {
				native = v.Update.Native
			}
			if u := v.Update; u.Append != nil && strings.TrimSpace(u.Append.Body) != "" {
				answered = true
			}
			if err := emit(v.Update); err != nil {
				return "", err
			}
		case *pb.RunResponse_Elicitation:
			q := v.Elicitation
			var p acp.CreateElicitationRequest
			if ask == nil || q.GetId() == 0 || seen[q.Id] || native == "" || json.Unmarshal(q.AcpRequest, &p) != nil ||
				p.Form == nil || p.Form.Session == nil || string(p.Form.Session.SessionId) != native {
				return "", errors.New("unexpected form request from daemon")
			}
			seen[q.Id] = true
			// Keep receiving updates, permissions and other forms while the
			// caller is deciding. All replies share the same serialized send.
			forms.Go(func() {
				result := ask(ctx, q.AcpRequest)
				if ctx.Err() != nil {
					return
				}
				// The SDK marshaler otherwise picks the first populated variant.
				answer, err := json.Marshal(result)
				if err != nil || !harness.ValidElicitationResponse(result) {
					cancel(errors.New("invalid form answer"))
					return
				}
				a := &pb.ElicitationAnswer{Id: q.Id, AcpResponse: answer}
				if err := send(&pb.RunRequest{Value: &pb.RunRequest_Elicited{Elicited: a}}); err != nil {
					cancel(err)
				}
			})
		case *pb.RunResponse_Recall:
			// Answered in line: the agent is waiting on this tool call.
			answer := &pb.RecallAnswer{Id: v.Recall.Id}
			if answer.Text, err = Recall(ctx, v.Recall.Query); err != nil {
				failure := err.Error()
				if start.Session.Host != "" {
					failure = "caller recall unavailable"
				}
				answer.Error = &failure
			}
			if err := send(&pb.RunRequest{Value: &pb.RunRequest_Recalled{Recalled: answer}}); err != nil {
				return "", err
			}
		case *pb.RunResponse_Permission:
			q := v.Permission
			decision := &pb.PermissionDecision{Id: q.Id}
			if policy == nil {
				decision.Allow = approve(q.Command)
			} else {
				decision.Allow = start.Session.Provider == harness.Claude && policy.remoteAllow(ctx, q.Command, q.AcpRequest)
				decision.Cancel = !decision.Allow
			}
			denied = denied || !decision.Allow
			if err := send(&pb.RunRequest{Value: &pb.RunRequest_Decision{Decision: decision}}); err != nil {
				return "", err
			}
		case *pb.RunResponse_StopReason:
			_, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				reason := acp.StopReason(v.StopReason)
				if reason == acp.StopReasonEndTurn && denied && !answered && !start.Session.Yolo && start.Session.Provider == harness.Antigravity {
					return reason, errors.New("permission denied and no answer from antigravity")
				}
				return reason, nil
			}
			if err == nil {
				err = errors.New("unexpected message after end of turn")
			}
			return "", err
		default:
			return "", errors.New("unknown delegation response")
		}
	}
}

// ToolsMCP is the harness MCP server every agent gets: recall from the bank
// all harnesses share, and delegate when the daemon accepts turns.
func ToolsMCP(yolo bool) map[string]harness.Server {
	self, err := os.Executable()
	if err != nil {
		return nil
	}
	args := []string{"mcp"}
	if !yolo {
		args = append(args, "--safe")
	}
	env := map[string]string{}
	for _, name := range []string{GRPCAddrEnv, delegateDepthEnv, recallTurnEnv, HistoryEnv} {
		if value := os.Getenv(name); value != "" {
			env[name] = value
		}
	}
	if strings.Contains(env[recallTurnEnv], "@") {
		env[MemoryBankEnv] = "off"
	}
	// The delegate tool starts this machine's daemon itself. One named by the
	// environment is someone else's to run, and is offered only while it serves.
	if env[GRPCAddrEnv] != "" && !daemonServing(env[GRPCAddrEnv]) {
		return map[string]harness.Server{"harness": {Command: self, Args: append(args, "--no-delegate"), Env: env}}
	}
	return map[string]harness.Server{"harness": {Command: self, Args: args, Env: env, Delegates: true}}
}

func daemonServing(addr string) bool {
	conn, err := dialDaemon(addr)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	health, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{})
	return err == nil && health.Status == healthpb.HealthCheckResponse_SERVING
}
