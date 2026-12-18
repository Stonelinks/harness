package cli

import (
	"context"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"

	pb "github.com/Stonelinks/harness/harness/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// openCallback serves one remote turn's calls back to this process: Recall
// for turn id, answered by search, and whatever register adds. It listens on
// a socket in a private directory here. path is the remote socket that flags
// forward to it; stop ends serving and removes the local socket.
func openCallback(id string, search recallFunc, register func(*grpc.Server)) (path string, flags []string, stop func(), err error) {
	dir, err := os.MkdirTemp("/tmp", "harness-")
	if err != nil {
		return "", nil, nil, err
	}
	local := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", local)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, nil, err
	}
	server := newServer()
	pb.RegisterDelegationServer(server, callback{id: id, search: search})
	if register != nil {
		register(server)
	}
	go func() { _ = server.Serve(l) }()
	path = "/tmp/harness-" + rand.Text() + "/callback.sock"
	flags = []string{"-o", "ExitOnForwardFailure=yes", "-R", path + ":" + local}
	return path, flags, func() {
		server.Stop()
		_ = os.RemoveAll(dir)
	}, nil
}

// callback answers Recall for its one turn and nothing else a daemon does.
type callback struct {
	pb.UnimplementedDelegationServer
	id     string
	search recallFunc
}

func (c callback) Recall(ctx context.Context, req *pb.RecallRequest) (*pb.RecallReply, error) {
	if req.Session != c.id {
		return nil, status.Errorf(codes.NotFound, "no running turn %s to recall for", req.Session)
	}
	text, err := c.search(ctx, req.Query)
	if err != nil {
		// Bank errors can contain the caller’s private URL.
		return nil, status.Error(codes.Unavailable, "caller recall unavailable")
	}
	return &pb.RecallReply{Text: text}, nil
}
