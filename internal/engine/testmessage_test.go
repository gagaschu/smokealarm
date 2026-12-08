package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gagaschu/smokealarm/internal/checks"
)

// targetStatus returns the status line of one target.
func (h *harness) targetStatus(name string) TargetStatus {
	h.t.Helper()
	for _, t := range h.engine.Status().Targets {
		if t.Name == name {
			return t
		}
	}
	h.t.Fatalf("no status for target %s", name)
	return TargetStatus{}
}

func TestSendTestReachesOnlyTheChosenTarget(t *testing.T) {
	h, second := twoTargets(t)

	if err := h.engine.SendTest(context.Background(), "second"); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if len(h.notifier.sent) != 0 {
		t.Errorf("the other target got %d messages, want none", len(h.notifier.sent))
	}
	if len(second.sent) != 1 {
		t.Fatalf("second got %d messages, want 1", len(second.sent))
	}
	n := second.sent[0]
	if len(n.New) != 1 || len(n.Reminders) != 0 || len(n.Resolved) != 0 {
		t.Fatalf("test message = %d new, %d reminders, %d resolved, want 1, 0, 0", len(n.New), len(n.Reminders), len(n.Resolved))
	}
	alert := n.New[0]
	if alert.Check != TestCheck || alert.Reason != "TestMessage" || alert.Severity != checks.Critical || !strings.Contains(alert.Message, "Nothing is broken") {
		t.Errorf("test alert = %+v", alert.Finding)
	}
	if !alert.Since.Equal(h.now) {
		t.Errorf("Since = %v, want %v", alert.Since, h.now)
	}

	status := h.targetStatus("second")
	if !status.LastTestAt.Equal(h.now) || status.LastTestError != "" {
		t.Errorf("test result = %v / %q, want %v / no error", status.LastTestAt, status.LastTestError, h.now)
	}
	if !status.LastSentAt.IsZero() {
		t.Error("a test message must not count as a real message")
	}
	if !h.targetStatus("fake").LastTestAt.IsZero() {
		t.Error("the other target has a test result")
	}
}

func TestSendTestLeavesRealMessagesAlone(t *testing.T) {
	h, second := twoTargets(t)
	h.findings = []checks.Finding{finding("a", checks.Critical)}
	h.mustRun(0)
	second.fail = true
	if err := h.run(2 * time.Minute); err == nil {
		t.Fatal("run with a failing target: no error")
	}
	owed := h.targetStatus("second")
	if owed.LastError == "" {
		t.Fatal("the failed message left no error")
	}

	// A test that works neither clears the error nor marks the problem as
	// told: the real message is still owed.
	second.fail = false
	h.now = h.now.Add(10 * time.Second)
	if err := h.engine.SendTest(context.Background(), "second"); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	status := h.targetStatus("second")
	if status.LastError != owed.LastError || !status.LastErrorAt.Equal(owed.LastErrorAt) || !status.LastSentAt.IsZero() {
		t.Errorf("the test changed the result of real messages: %+v", status)
	}

	h.mustRun(time.Minute)
	wantNotifications(t, second, "new:test-message/reminders:/resolved:", "new:a/reminders:/resolved:")
	wantNotifications(t, h.notifier, "new:a/reminders:/resolved:")
}

func TestSendTestAFailedTest(t *testing.T) {
	h, second := twoTargets(t)
	second.fail = true

	err := h.engine.SendTest(context.Background(), "second")
	if err == nil || !strings.Contains(err.Error(), "second (test)") {
		t.Fatalf("SendTest = %v, want an error naming the target", err)
	}
	status := h.targetStatus("second")
	if status.LastTestError == "" || !status.LastTestAt.Equal(h.now) {
		t.Errorf("test result = %v / %q, want the error", status.LastTestAt, status.LastTestError)
	}
	if status.LastError != "" {
		t.Errorf("a failed test set the error of real messages: %q", status.LastError)
	}

	// The next test that works clears it.
	second.fail = false
	if err := h.engine.SendTest(context.Background(), "second"); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if got := h.targetStatus("second").LastTestError; got != "" {
		t.Errorf("LastTestError = %q after a test that worked", got)
	}
}

func TestSendTestToAMutedTarget(t *testing.T) {
	h, second := twoTargets(t)
	h.mute("second")

	if err := h.engine.SendTest(context.Background(), "second"); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if len(second.sent) != 1 {
		t.Errorf("muted target got %d test messages, want 1", len(second.sent))
	}
}

func TestSendTestWithTheBuiltInTemplate(t *testing.T) {
	h, second := twoTargets(t)
	second.fallback = true

	if err := h.engine.SendTest(context.Background(), "second"); err != nil {
		t.Fatalf("SendTest = %v, want nil: the message went out", err)
	}
	status := h.targetStatus("second")
	if status.LastTestError != "" || !strings.Contains(status.LastTestTemplateError, "chat.tmpl") {
		t.Errorf("test result = %q / %q, want no error and the template", status.LastTestError, status.LastTestTemplateError)
	}
	if status.TemplateError != "" {
		t.Error("a test changed the template result of real messages")
	}
}

func TestSendTestToAnUnknownTarget(t *testing.T) {
	h := newHarness(t)
	if err := h.engine.SendTest(context.Background(), "nope"); err == nil {
		t.Fatal("SendTest to an unknown target: no error")
	}
	if h.notifier.attempts != 0 {
		t.Error("something was sent")
	}
}

func TestSendTestOneAtATimePerTarget(t *testing.T) {
	h, second := twoTargets(t)
	var during, other error
	var running bool
	second.onSend = func() {
		second.onSend = nil
		running = h.targetStatus("second").TestRunning
		during = h.engine.SendTest(context.Background(), "second")
		other = h.engine.SendTest(context.Background(), "fake")
	}

	if err := h.engine.SendTest(context.Background(), "second"); err != nil {
		t.Fatalf("SendTest: %v", err)
	}
	if !running {
		t.Error("the status does not say that the test is running")
	}
	if !errors.Is(during, ErrTestRunning) {
		t.Errorf("second test while the first runs = %v, want ErrTestRunning", during)
	}
	if other != nil {
		t.Errorf("a test to another target was held back: %v", other)
	}
	if second.attempts != 1 || len(h.notifier.sent) != 1 {
		t.Errorf("sent %d to second and %d to fake, want 1 each", second.attempts, len(h.notifier.sent))
	}
	status := h.targetStatus("second")
	if status.TestRunning || status.LastTestError != "" || !status.LastTestAt.Equal(h.now) {
		t.Errorf("after the test: %+v", status)
	}

	// Once it is done, the next test goes out again, also after a failure.
	second.fail = true
	if err := h.engine.SendTest(context.Background(), "second"); err == nil || errors.Is(err, ErrTestRunning) {
		t.Fatalf("SendTest = %v, want the send error", err)
	}
	second.fail = false
	if err := h.engine.SendTest(context.Background(), "second"); err != nil {
		t.Fatalf("SendTest after a failed test: %v", err)
	}
}
