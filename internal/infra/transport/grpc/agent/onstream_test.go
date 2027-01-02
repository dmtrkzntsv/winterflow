package agent

import (
	"context"
	"errors"
	"io"
	"testing"

	"winterflow/internal/infra/transport/grpc/proto"
	"winterflow/pkg/logger"

	"google.golang.org/grpc"
)

// endingStream ends when end is closed.
type endingStream struct {
	*fakeStream
	end chan struct{}
}

func (s endingStream) Recv() (*proto.ServerCommand, error) { <-s.end; return nil, io.EOF }

// streamClient answers each stream it is given.
type streamClient struct {
	proto.AgentServiceClient
	next chan endingStream
}

func (c streamClient) AgentStream(context.Context, ...grpc.CallOption) (grpc.BidiStreamingClient[proto.AgentMessage, proto.ServerCommand], error) {
	select {
	case s := <-c.next:
		return s, nil
	default:
		return nil, errors.New("no hub")
	}
}

// Every new stream is told of once it carries events, after its first heartbeat,
// which has the hub see the server as online.
func TestOnStream(t *testing.T) {
	a := NewAgent(logger.NewLogger(logger.LoggerConfiguration{LogLevel: "error", Service: "test"}), nil, "agent-1")
	client := streamClient{next: make(chan endingStream, 1)}
	a.client, a.registered = client, true
	told := make(chan struct{}, 4)
	a.SetOnStream(func() {
		if err := a.SendEvent("apps.status", []byte("{}")); err != nil {
			t.Errorf("told of a stream that takes no event: %v", err)
		}
		told <- struct{}{}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.StartStream(ctx); err == nil {
		t.Fatal("a stream without a hub")
	}
	for range 2 {
		s := endingStream{newFakeStream(), make(chan struct{})}
		client.next <- s
		if err := a.StartStream(ctx); err != nil {
			t.Fatal(err)
		}
		await(t, told, "the new stream")
		s.mu.Lock()
		if len(s.sent) != 2 || s.sent[0].GetHeartbeat() == nil || s.sent[1].GetEvent() == nil {
			t.Errorf("sent %v", s.sent)
		}
		s.mu.Unlock()
		done := a.streamDone
		close(s.end)
		await(t, done, "the stream's end")
	}
	if len(told) != 0 {
		t.Error("told without a stream")
	}
}
