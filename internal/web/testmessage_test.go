package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gagaschu/smokealarm/internal/engine"
)

// testMessageEnv is muteEnv with a fake SendTest that records the targets it
// was asked for and returns sendErr.
func testMessageEnv(t *testing.T) (*testEnv, *http.Cookie, *[]string, *error) {
	e, cookie := muteEnv(t)
	var asked []string
	var sendErr error
	e.server.SendTest = func(ctx context.Context, name string) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("SendTest got a context without a deadline")
		}
		asked = append(asked, name)
		return sendErr
	}
	return e, cookie, &asked, &sendErr
}

func TestSendTestMessage(t *testing.T) {
	e, cookie, asked, _ := testMessageEnv(t)

	for _, name := range []string{"mail", telegramTarget} {
		rec := e.do(http.MethodPost, "/targets/"+url.PathEscape(name)+"/test", nil, cookie)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/status" {
			t.Fatalf("%s: status %d, location %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
	if strings.Join(*asked, ",") != "mail,"+telegramTarget {
		t.Errorf("SendTest was asked for %q", *asked)
	}
	if len(e.mutes()) != 0 {
		t.Errorf("a test changed the mutes: %v", e.mutes())
	}
}

func TestSendTestMessageThatFailsStillRedirects(t *testing.T) {
	e, cookie, _, sendErr := testMessageEnv(t)
	*sendErr = errors.New("connection refused")

	rec := e.do(http.MethodPost, "/targets/mail/test", nil, cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/status" {
		t.Errorf("status %d, location %q, want the redirect to the status page", rec.Code, rec.Header().Get("Location"))
	}
}

func TestSendTestMessageToAMutedTarget(t *testing.T) {
	e, cookie, asked, _ := testMessageEnv(t)
	e.do(http.MethodPost, "/targets/mail/mute", nil, cookie)

	body := e.do(http.MethodGet, "/status", nil, cookie).Body.String()
	if strings.Count(body, "Send test") != 2 {
		t.Error("every target, also the one that is off, needs a Send test button")
	}
	if rec := e.do(http.MethodPost, "/targets/mail/test", nil, cookie); rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if len(*asked) != 1 {
		t.Errorf("SendTest was asked %d times, want 1", len(*asked))
	}
}

func TestSendTestMessageUnknownTargetIs404(t *testing.T) {
	e, cookie, asked, _ := testMessageEnv(t)
	e.status.Targets = append(e.status.Targets, e.status.Targets[0])
	e.status.Targets[2].Name = "log"

	for _, path := range []string{"/targets/nope/test", "/targets/log/test"} {
		if rec := e.do(http.MethodPost, path, nil, cookie); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, rec.Code)
		}
	}
	if len(*asked) != 0 {
		t.Errorf("SendTest was asked for %q", *asked)
	}
}

func TestSendTestMessageNeedsSessionAndSameOrigin(t *testing.T) {
	e, cookie, asked, _ := testMessageEnv(t)

	rec := e.do(http.MethodPost, "/targets/mail/test", nil, nil)
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Errorf("without session: status %d, location %q", rec.Code, rec.Header().Get("Location"))
	}

	req := httptest.NewRequest(http.MethodPost, "/targets/mail/test", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site: status = %d, want 403", rec.Code)
	}
	if len(*asked) != 0 {
		t.Errorf("SendTest was asked for %q", *asked)
	}
}

func TestStatusPageShowsTestResults(t *testing.T) {
	e, cookie := muteEnv(t)
	tested := testNow.Add(-time.Minute)
	e.status.Targets[0].LastTestAt = tested
	e.status.Targets[1].LastTestAt = tested
	e.status.Targets[1].LastTestError = `telegram: status 400 <Bad Request: chat not found>`

	body := e.do(http.MethodGet, "/status", nil, cookie).Body.String()
	for _, want := range []string{
		`action="/targets/mail/test"`,
		`action="/targets/telegram:-100123/test"`,
		"Last test sent",
		"Last test failed: telegram: status 400 &lt;Bad Request: chat not found&gt;",
		"(" + tested.Format(timeFormat) + ")",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("status page lacks %q", want)
		}
	}
	if strings.Contains(body, `<span class="pill alert">sending failed</span>`) {
		t.Error("a failed test shows as a failed real message")
	}

	e.status.Targets[0].LastTestTemplateError = "template chat.tmpl failed"
	body = e.do(http.MethodGet, "/status", nil, cookie).Body.String()
	if !strings.Contains(body, "Built-in template used: template chat.tmpl failed") {
		t.Error("status page does not say that the test used the built-in template")
	}
}

func TestSendTestMessageWhileOneIsRunning(t *testing.T) {
	e, cookie, asked, sendErr := testMessageEnv(t)
	*sendErr = fmt.Errorf("send: %w", engine.ErrTestRunning)

	rec := e.do(http.MethodPost, "/targets/mail/test", nil, cookie)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/status" {
		t.Errorf("status %d, location %q, want the redirect to the status page", rec.Code, rec.Header().Get("Location"))
	}
	if len(*asked) != 1 {
		t.Errorf("SendTest was asked %d times, want 1", len(*asked))
	}
}

func TestStatusPageShowsARunningTest(t *testing.T) {
	e, cookie := muteEnv(t)
	e.status.Targets[0].TestRunning = true
	e.status.Targets[0].LastTestAt = testNow.Add(-time.Hour)

	body := e.do(http.MethodGet, "/status", nil, cookie).Body.String()
	if !strings.Contains(body, "Test message is being sent") {
		t.Error("status page does not say that a test is running")
	}
	if strings.Count(body, `type="submit" disabled>`) != 1 {
		t.Error("the Send test button of the running test is not disabled, or another one is")
	}
	if strings.Contains(body, "Last test sent") {
		t.Error("status page shows the old result while a test is running")
	}
}

func TestStatusPageWithoutTestSaysNothingAboutTests(t *testing.T) {
	e, cookie := muteEnv(t)
	body := e.do(http.MethodGet, "/status", nil, cookie).Body.String()
	if strings.Contains(body, "Last test") {
		t.Error("status page shows a test result although no test was sent")
	}
}
