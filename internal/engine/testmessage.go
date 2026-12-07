package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gagaschu/smokealarm/internal/checks"
	"github.com/gagaschu/smokealarm/internal/notify"
)

// TestCheck is the check name of the made-up problem in a test message. A
// webhook receiver can use it to tell a test from a real alarm.
const TestCheck = "test-message"

// testMessageText says in every format that nothing is broken.
const testMessageText = "Test message from the status page of smokealarm. Nothing is broken; no action needed."

// TestNotification is the message of the "Send test" button: one made-up
// problem, sent through the target's normal format, so the user's message
// templates are tried too.
func (e *Engine) TestNotification(now time.Time) notify.Notification {
	return notify.Notification{
		New: []notify.Alert{{
			Finding: checks.Finding{
				Key:      TestCheck,
				Check:    TestCheck,
				Severity: checks.Warning,
				Object:   checks.ObjectRef{Kind: "Test", Name: "smokealarm"},
				Reason:   "TestMessage",
				Message:  testMessageText,
			},
			Since: now,
		}},
		BaseURL:  e.BaseURL,
		Location: e.Location,
	}
}

// SendTest sends a test message to one target at once, also to a target that
// is switched off: the click is meant for exactly this target, so neither
// muting nor routing applies. It changes nothing that real messages rely on
// (the markers in the database, the last success and the last error), so a
// test can neither hide nor repeat a real message. Its result is kept on its
// own for the status page.
func (e *Engine) SendTest(ctx context.Context, name string) error {
	var target notify.Notifier
	for _, n := range e.Notifiers {
		if n.Name() == name {
			target = n
		}
	}
	if target == nil {
		return fmt.Errorf("send test message: no notification target %q", name)
	}

	now := e.Now()
	err := target.Send(ctx, e.TestNotification(now))
	var fallback *notify.FallbackError
	if errors.As(err, &fallback) {
		// The message went out, only with the built-in template.
		e.setTestResult(name, nil, err, now)
		e.Logger.Warn("test message sent with the built-in template", "target", target.Description(), "error", err)
		return nil
	}
	e.setTestResult(name, err, nil, now)
	if err != nil {
		return fmt.Errorf("send test message via %s: %w", target.Description(), err)
	}
	e.Logger.Info("test message sent", "target", target.Description())
	return nil
}

// setTestResult remembers the last test of a target: sendErr if it was not
// delivered, templateErr if it went out with the built-in template.
func (e *Engine) setTestResult(target string, sendErr, templateErr error, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.targets == nil {
		e.targets = map[string]TargetStatus{}
	}
	status := e.targets[target]
	status.LastTestAt = now
	status.LastTestError = ""
	status.LastTestTemplateError = ""
	if sendErr != nil {
		status.LastTestError = sendErr.Error()
	}
	if templateErr != nil {
		status.LastTestTemplateError = templateErr.Error()
	}
	e.targets[target] = status
}
