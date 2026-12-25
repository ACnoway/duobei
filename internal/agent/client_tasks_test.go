package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ACnoway/duobei/internal/protocol"
)

func captureClient(t *testing.T, exec TaskExecutor) *Client {
	t.Helper()
	return NewClient("", Config{StateDir: t.TempDir(), Capture: &protocol.CaptureProfile{
		Source: "local-source", Repo: "local-repo", NativeID: "native",
	}}, TLSOptions{}, exec)
}

func captureControl(kind string) protocol.Envelope {
	e := protocol.Envelope{V: protocol.ProtocolVersion, Type: kind, NodeID: "node", Generation: 7, Epoch: 1, AttemptID: "rc_test"}
	switch kind {
	case protocol.TypeTaskOffer:
		e.Payload, _ = json.Marshal(protocol.TaskOfferPayload{Op: protocol.CaptureOp, TargetID: "native"})
	case protocol.TypeTaskStart:
		e.Payload, _ = json.Marshal(protocol.TaskStartPayload{Op: protocol.CaptureOp, Spec: json.RawMessage(`"native"`)})
	}
	return e
}

func captureSession(t *testing.T, c *Client, out chan protocol.Envelope) *taskSession {
	t.Helper()
	ready := protocol.ReadyPayload{NodeID: "node", Generation: 7, HeartbeatSec: 15}
	return newTaskSession(t.Context(), c, ready, func(env protocol.Envelope) error {
		out <- env
		return nil
	})
}

func TestCaptureRequiresLocalGrantAndFreshAcceptance(t *testing.T) {
	var calls atomic.Int32
	c := captureClient(t, func(context.Context, string, protocol.TaskStartPayload, func(int, string)) protocol.TaskResultPayload {
		calls.Add(1)
		return protocol.TaskResultPayload{}
	})
	out := make(chan protocol.Envelope, 32)
	s := captureSession(t, c, out)
	defer s.close()
	offer, start := captureControl(protocol.TypeTaskOffer), captureControl(protocol.TypeTaskStart)
	s.handle(start) // unsolicited
	grant, exec := c.Cfg.Capture, c.Executor
	c.Cfg.Capture = nil
	s.handle(offer)
	c.Cfg.Capture, c.Executor = grant, nil
	s.handle(offer)
	c.Executor = exec
	bad := offer
	bad.AttemptID = "att_other"
	s.handle(bad)
	bad = offer
	bad.Payload = json.RawMessage(`{"op":"restore","targetId":"native"}`)
	s.handle(bad)
	bad.Payload = json.RawMessage(`{"op":"profile.capture","targetId":"other"}`)
	s.handle(bad)
	for range 5 {
		if len(out) == 0 || (<-out).Type != protocol.TypeTaskReject {
			t.Fatal("unauthorized offer was not rejected")
		}
	}
	for _, payload := range []string{
		`{"op":"restore","spec":"native"}`, `{"op":"profile.capture","spec":"other"}`,
		`{"op":"profile.capture","spec":{"nativeID":"native"}}`,
		`{"op":"profile.capture","spec":"native","secrets":{"token":"private"}}`,
		`{"op":"profile.capture","spec":"native","paths":["/"]}`,
	} {
		s.handle(offer)
		bad = start
		bad.Payload = json.RawMessage(payload)
		s.handle(bad)
		if len(out) == 0 || (<-out).Type != protocol.TypeTaskAccept || len(s.accepted) != 0 {
			t.Fatal("malformed start did not consume its grant")
		}
	}
	s.handle(offer)
	for _, change := range []func(*protocol.Envelope){
		func(e *protocol.Envelope) { e.NodeID = "other" }, func(e *protocol.Envelope) { e.Generation++ },
		func(e *protocol.Envelope) { e.AttemptID = "rc_other" }, func(e *protocol.Envelope) { e.Epoch++ },
	} {
		bad = start
		change(&bad)
		s.handle(bad)
	}
	s.accepted[offer.AttemptID] = acceptedOffer{target: "native", expires: time.Now().Add(-time.Second)}
	s.handle(start)
	s.handle(offer)
	s.close()
	next := captureSession(t, c, out)
	next.handle(start)
	next.close()
	if calls.Load() != 0 || len(c.loadJournalItems()) != 0 {
		t.Fatal("a stale, unmatched or malformed start launched a task")
	}
}

func TestCaptureOnceRetryAndExactAck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		c := captureClient(t, func(ctx context.Context, id string, start protocol.TaskStartPayload, emit func(int, string)) protocol.TaskResultPayload {
			calls.Add(1)
			if id != "rc_test" || start.Op != protocol.CaptureOp || string(start.Spec) != `"native"` || start.Secrets != nil {
				t.Error("unexpected executor arguments")
			}
			emit(1, "private tool output")
			select {
			case <-ctx.Done():
				t.Error("unexpected cancellation")
			case <-release:
			}
			return protocol.TaskResultPayload{Outcome: "succeeded", Complete: true, Data: json.RawMessage(`"private"`)}
		})
		in, out := make(chan protocol.Envelope, 32), make(chan protocol.Envelope, 32)
		s := captureSession(t, c, out)
		done := make(chan struct{})
		go func() { defer close(done); _ = s.serve(in) }()
		defer func() { s.cancel(); <-done; s.close() }()
		expect := func(kind string) protocol.Envelope {
			t.Helper()
			synctest.Wait()
			if len(out) == 0 {
				t.Fatalf("missing %s", kind)
			}
			e := <-out
			if e.Type != kind || e.NodeID != "node" || e.Generation != 7 || bytes.Contains(e.Payload, []byte("private")) {
				t.Fatalf("unexpected or unsafe message: %s", e.Type)
			}
			return e
		}
		offer, start := captureControl(protocol.TypeTaskOffer), captureControl(protocol.TypeTaskStart)
		in <- offer
		in <- start
		expect(protocol.TypeTaskAccept)
		expect(protocol.TypeTaskProgress)
		in <- offer
		in <- start
		cancel := captureControl(protocol.TypeTaskCancel)
		cancel.Epoch++
		in <- cancel
		expect(protocol.TypeTaskReject)
		if j, err := c.readJournal(offer.AttemptID); err != nil || j.State != "running" || c.claimRunning(*j) == nil {
			t.Fatal("missing or non-exclusive running guard")
		}
		close(release)
		if result := expect(protocol.TypeTaskResult); result.Seq != 2 || result.Epoch != 1 {
			t.Fatal("bad result sequence")
		}
		ack := captureControl(protocol.TypeAck)
		ack.Payload = json.RawMessage(`{"ackSeq":2}`)
		for _, change := range []func(*protocol.Envelope){
			func(e *protocol.Envelope) { e.NodeID = "" }, func(e *protocol.Envelope) { e.Generation-- },
			func(e *protocol.Envelope) { e.Epoch = 0 }, func(e *protocol.Envelope) { e.Seq = 3 },
			func(e *protocol.Envelope) { e.Payload = json.RawMessage(`{"ackSeq":1}`) },
			func(e *protocol.Envelope) { e.Payload = json.RawMessage(`{"ackSeq":3}`) },
		} {
			bad := ack
			change(&bad)
			in <- bad
		}
		in <- offer
		in <- start
		expect(protocol.TypeTaskReject)
		time.Sleep(15 * time.Second)
		expect(protocol.TypeHeartbeat)
		r := expect(protocol.TypeReconcileReport)
		var report protocol.ReconcileReportPayload
		if json.Unmarshal(r.Payload, &report) != nil || len(report.Items) != 1 || report.Items[0].LastSeq != 2 || report.Items[0].State != "finished" {
			t.Fatal("unacknowledged result not retried")
		}
		in <- ack
		in <- offer
		in <- start
		expect(protocol.TypeTaskReject)
		j, err := c.readJournal(offer.AttemptID)
		if err != nil || j.State != "acked" || j.Result != nil || calls.Load() != 1 || len(c.loadJournalItems()) != 0 {
			t.Fatal("did not replace result with a replay guard")
		}
	})
}

func TestCaptureFailedPersistenceStopsSessionWithoutSending(t *testing.T) {
	release := make(chan struct{})
	c := captureClient(t, func(ctx context.Context, _ string, _ protocol.TaskStartPayload, _ func(int, string)) protocol.TaskResultPayload {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return protocol.TaskResultPayload{Outcome: "succeeded"}
	})
	out := make(chan protocol.Envelope, 4)
	s := captureSession(t, c, out)
	defer s.close()
	s.handle(captureControl(protocol.TypeTaskOffer))
	s.handle(captureControl(protocol.TypeTaskStart))
	// Keep the original guard intact but make the replacement path unusable.
	if err := os.Rename(c.journalDir(), c.journalDir()+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.journalDir(), []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-s.ctx.Done():
	case <-s.completed:
		t.Fatal("published an unpersisted result")
	case <-time.After(5 * time.Second):
		t.Fatal("did not disconnect after persistence failure")
	}
	if len(out) != 1 || (<-out).Type != protocol.TypeTaskAccept {
		t.Fatal("unexpected message after persistence failure")
	}
}

func TestCaptureDisconnectJoinsAndReconcilesWithoutRestart(t *testing.T) {
	var calls atomic.Int32
	c := captureClient(t, func(ctx context.Context, _ string, _ protocol.TaskStartPayload, _ func(int, string)) protocol.TaskResultPayload {
		calls.Add(1)
		<-ctx.Done()
		return protocol.TaskResultPayload{Outcome: "cancelled"}
	})
	out := make(chan protocol.Envelope, 16)
	offer := captureControl(protocol.TypeTaskOffer)
	s := captureSession(t, c, out)
	s.handle(offer)
	s.handle(captureControl(protocol.TypeTaskStart))
	s.close()
	if len(out) != 1 || (<-out).Type != protocol.TypeTaskAccept {
		t.Fatal("sent result on closed connection")
	}
	j, err := c.readJournal(offer.AttemptID)
	if err != nil || j.State != "finished" || j.Result == nil || j.Result.Outcome != "cancelled" {
		t.Fatal("disconnect returned before durable completion")
	}
	for _, e := range []journalEntry{
		{AttemptID: "rc_pending", State: "accepted"},
		{AttemptID: "rc_stale", Epoch: 1, NodeID: "node", Generation: 7, State: "running"},
		{AttemptID: "rc_other", Epoch: 1, NodeID: "other", Generation: 7, State: "finished", LastSeq: 1, Result: j.Result},
	} {
		if err := c.writeJournal(e); err != nil {
			t.Fatal(err)
		}
	}
	next := captureSession(t, c, out)
	defer next.close()
	in := make(chan protocol.Envelope)
	close(in)
	_ = next.serve(in)
	var rep protocol.ReconcileReportPayload
	if len(out) != 1 || json.Unmarshal((<-out).Payload, &rep) != nil || len(rep.Items) != 2 {
		t.Fatal("missing, stale accepted or foreign reconciliation items")
	}
	if _, err := c.readJournal("rc_pending"); !os.IsNotExist(err) {
		t.Fatal("legacy acceptance left on disk")
	}
	if rep.Items[0].AttemptID != "rc_stale" || rep.Items[0].State != "unknown_hold" || rep.Items[1].State != "finished" {
		t.Fatal("reported a dead executor as live")
	}
	r := captureControl(protocol.TypeReconcileResolve)
	r.AttemptID, r.Epoch = "", 0
	r.Payload = json.RawMessage(`{"resolutions":[{"attemptId":"rc_test","action":"unknown_hold","ackSeq":1},{"attemptId":"rc_test","action":"acked","ackSeq":2},{"attemptId":"rc_stale","action":"acked","ackSeq":1}]}`)
	next.handle(r)
	r.Payload = json.RawMessage(`{"resolutions":[{"attemptId":"rc_test","action":"acked","ackSeq":1}]}`)
	r.Generation--
	next.handle(r)
	if j, err := c.readJournal(offer.AttemptID); err != nil || j.State != "finished" {
		t.Fatal("stale or inexact resolution discarded result")
	}
	r.Generation++
	next.handle(r)
	if j, err := c.readJournal(offer.AttemptID); err != nil || j.State != "acked" {
		t.Fatal("exact reconciliation did not clear result")
	}
	for _, id := range []string{"rc_test", "rc_stale"} {
		offer.AttemptID = id
		next.handle(offer)
		if len(out) == 0 || (<-out).Type != protocol.TypeTaskReject || calls.Load() != 1 {
			t.Fatal("replayed an acknowledged or indeterminate attempt")
		}
	}
}
