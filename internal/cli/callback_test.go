package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Stonelinks/harness"
	pb "github.com/Stonelinks/harness/harness/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCallbackRecallsOnlyItsTurn(t *testing.T) {
	path, flags, done, err := openCallback("turn", func(_ context.Context, q string) (string, error) { return "about " + q, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	forward := flags[len(flags)-1]
	if !strings.HasPrefix(path, "/tmp/harness-") || !strings.HasPrefix(forward, path+":") || !strings.Contains(strings.Join(flags, " "), "ExitOnForwardFailure=yes") {
		t.Fatalf("path %s, flags %q", path, flags)
	}
	local := strings.TrimPrefix(forward, path+":")
	conn, err := dialDaemon("unix:" + local)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	client := pb.NewDelegationClient(conn)
	if reply, err := client.Recall(t.Context(), &pb.RecallRequest{Session: "turn", Query: "x"}); err != nil || reply.Text != "about x" {
		t.Fatalf("recall: %v %v", reply, err)
	}
	if _, err := client.Recall(t.Context(), &pb.RecallRequest{Session: "other", Query: "x"}); status.Code(err) != codes.NotFound {
		t.Errorf("another turn's recall: %v", err)
	}
	if run, err := client.Run(t.Context()); err == nil {
		if _, err = run.Recv(); status.Code(err) != codes.Unimplemented {
			t.Errorf("the callback runs turns: %v", err)
		}
	}
	done()
	if _, err := os.Stat(filepath.Dir(local)); !os.IsNotExist(err) {
		t.Errorf("local socket dir left behind: %v", err)
	}
}

func TestRemoteTurnNeedsAbsoluteDir(t *testing.T) {
	type wrapper struct{ harness.SSH }
	for _, via := range []harness.Transport{wrapper{harness.SSH{Host: "box"}}, harness.SSH{Host: "box"}, &harness.SSH{Host: "box"}} {
		if _, _, err := (Config{}).ACPPrompt(t.Context(), harness.ACPRequest{Via: via, Harness: "codex", Dir: "project"}); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("%T: %v", via, err)
		}
	}
}
