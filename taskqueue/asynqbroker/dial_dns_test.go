package asynqbroker

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jinleili-zz/nsp-platform/taskqueue"
	"github.com/redis/go-redis/v9"
	"golang.org/x/net/dns/dnsmessage"
)

// Use the Go resolver against an in-process UDP server. Only queries made
// after recovery get an answer. Lost responses never reach the caller.
func serveTestDNS(t *testing.T, ip net.IP, up *atomic.Bool) string {
	t.Helper()
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { server.Close(); <-done })
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, peer, err := server.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if !up.Load() {
				continue
			}
			var msg dnsmessage.Message
			if err := msg.Unpack(buf[:n]); err != nil || len(msg.Questions) != 1 {
				t.Errorf("DNS request: %v", err)
				return
			}
			q := msg.Questions[0]
			msg.Response = true
			msg.RecursionAvailable = true
			msg.Additionals = nil
			if q.Type == dnsmessage.TypeA {
				msg.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, Type: q.Type},
					Body:   &dnsmessage.AResource{A: [4]byte(ip.To4())},
				}}
			}
			packet, err := msg.Pack()
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = server.WriteToUDP(packet, peer); err != nil {
				return
			}
		}
	}()
	return server.LocalAddr().String()
}

func TestPublishDialConcurrentRecovery(t *testing.T) {
	mr, opt := newMiniredis(t)
	var up atomic.Bool
	dnsAddr := serveTestDNS(t, mr.Server().Addr().IP, &up)
	cluster := asynq.RedisClusterClientOpt{Addrs: []string{net.JoinHostPort("publisher.invalid.", mr.Port())}}
	policy := withDialPolicy(cluster, BrokerConfig{}).(*publishConnOpt)
	var created, queried atomic.Int32
	first := make(chan struct{}, 1)
	policy.newResolver = func() *net.Resolver {
		generation := created.Add(1)
		return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			queried.Store(generation)
			select {
			case first <- struct{}{}:
			default:
			}
			return (&net.Dialer{}).DialContext(ctx, "udp4", dnsAddr)
		}}
	}
	broker := NewBroker(policy)
	defer broker.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	type result struct {
		payload string
		info    *taskqueue.TaskInfo
		err     error
	}
	results := make(chan result, 2)
	for i := range 2 {
		go func() {
			payload := fmt.Sprintf(`{"id":%d}`, i)
			info, err := broker.Publish(ctx, &taskqueue.Task{Type: "callback", Queue: "callbacks", Payload: []byte(payload)})
			results <- result{payload, info, err}
		}()
	}
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal("no DNS lookup")
	}
	time.Sleep(1800 * time.Millisecond)
	up.Store(true)
	want := map[string]string{}
	for range 2 {
		res := <-results
		if res.err != nil {
			t.Errorf("publish after DNS recovery: %v", res.err)
			continue
		}
		want[res.info.BrokerTaskID] = res.payload
	}
	if queried.Load() != 3 || created.Load() != 3 {
		t.Errorf("created %d resolvers, last query used %d, want 3 each", created.Load(), queried.Load())
	}
	if len(want) != 2 {
		t.Fatalf("got %d distinct task IDs, want 2", len(want))
	}
	inspector := newInspectorForTest(t, opt)
	tasks, err := inspector.ListTasks(ctx, "callbacks", taskqueue.TaskStatePending, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tasks.Total != 2 {
		t.Fatalf("pending=%d, want 2", tasks.Total)
	}
	for _, item := range tasks.Tasks {
		if p, ok := want[item.ID]; !ok || p != string(item.Payload) {
			t.Fatalf("unexpected ID or payload: %s %s", item.ID, item.Payload)
		}
		delete(want, item.ID)
	}
	if len(want) != 0 {
		t.Fatalf("missing tasks: %v", want)
	}
}

// A connection error observed after EVAL can mean Redis committed the task.
// Retrying Publish would allocate a different task ID.
type lostReplyHook struct{ lost atomic.Bool }

func (*lostReplyHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (*lostReplyHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *lostReplyHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && (cmd.Name() == "eval" || cmd.Name() == "evalsha") && h.lost.CompareAndSwap(false, true) {
			return io.EOF
		}
		return err
	}
}

func TestPublishDoesNotReplayLostReply(t *testing.T) {
	mr, opt := newMiniredis(t)
	policy := withDialPolicy(opt, BrokerConfig{}).(*publishConnOpt)
	factory := policy.client
	hook := &lostReplyHook{}
	policy.client = func(dial redis.DialHook) redis.UniversalClient {
		c := factory(dial)
		c.AddHook(hook)
		return c
	}
	b := NewBroker(policy)
	defer b.Close()
	info, err := b.Publish(t.Context(), &taskqueue.Task{Type: "callback", Queue: "callbacks", Payload: []byte("result")})
	if !hook.lost.Load() || err == nil || info != nil {
		t.Fatalf("want unknown outcome, got info=%v err=%v", info, err)
	}
	ids, err := mr.List("asynq:{callbacks}:pending")
	if err != nil || len(ids) != 1 {
		t.Fatalf("pending IDs=%v err=%v, want original task only", ids, err)
	}
}
