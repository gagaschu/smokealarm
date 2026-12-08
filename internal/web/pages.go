package web

import (
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gagaschu/smokealarm/internal/auth"
	"github.com/gagaschu/smokealarm/internal/checks"
	"github.com/gagaschu/smokealarm/internal/engine"
	"github.com/gagaschu/smokealarm/internal/store"
)

// Limits and formats for the pages.
const (
	historyLimit = 200
	formBodyMax  = 4 << 10 // our forms are tiny; refuse anything bigger
	timeFormat   = "2006-01-02 15:04:05 MST"

	// historyTimeFormat is shorter than timeFormat to save space in the
	// table; the column header says which time zone the times are in.
	historyTimeFormat = "2006-01-02 15:04"
)

// page is everything the templates can show. Each page uses its own part.
type page struct {
	Title   string
	Active  string // which navigation entry is highlighted
	ShowNav bool
	Refresh bool // reload the page every 30 seconds
	// Zone is the name of the time zone of all times on the page, for the
	// column headers and the downtime form. render fills it in.
	Zone string

	// login and downtime form
	Error string
	// OIDCName is the name in the button "Login with ...". Empty means OIDC is
	// off and there is no button.
	OIDCName string

	// overview
	Problems          []problemView
	HeldBack          []heldBackView // problems waiting for a down node, by node
	CriticalCount     int            // for the counters below the heading
	WarningCount      int
	CanAcknowledgeAny bool // explains the button once, not on every problem
	AcknowledgedAny   bool // the same for removing an acknowledgement
	WaitingFirstRun   bool
	AllGood           bool
	APIProblem        *apiProblemView   // nil if the data is up to date
	MutedTargets      []mutedTargetView // notification targets that are switched off
	LastRun           string
	LastRunAgo        string

	// history
	History    []historyView
	Namespaces []string
	Namespace  string
	Truncated  bool
	Limit      int

	// status
	Status statusView

	// downtimes
	Downtimes    []downtimeView
	DowntimeForm downtimeFormView
}

type problemView struct {
	ID             int64
	Severity       string // "critical" or "warning", also used as CSS class
	Object         string
	Reason         string
	Message        string
	Since          string // exact time
	Age            string // how long ago
	CanAcknowledge bool   // critical and not acknowledged yet
	AcknowledgedAt string // exact time, empty if not acknowledged
	GoneSince      string // exact time, empty unless it is waiting for RESOLVE_AFTER
	GoneAge        string
	DowntimeUntil  string // end of the running downtime, empty if there is none
	NotifiesOnly   string // "slack, mail" if not every target hears about it
	NotifiesNobody bool   // no target hears about it (a warning for critical-only targets)
	HoldsBack      int    // for a node that is down: how many problems it holds back
}

// heldBackView is a node that is down and the problems it holds back. It is
// shown also when the node itself is ignored and so not on the page.
type heldBackView struct {
	Node     string
	Problems []problemView // only Severity, Object, Reason, Message, Since and Age are set
}

type historyView struct {
	ID             int64
	Severity       string
	Object         string
	Reason         string
	Message        string
	ResolvedAt     string
	Lasted         string
	DowntimeUntil  string // end of the running downtime, empty if there is none
	NotifiesOnly   string // as in problemView
	NotifiesNobody bool
}

type statusView struct {
	LastRun      string
	LastRunError string
	APIProblem   *apiProblemView
	Checks       []checkView
	Targets      []targetView
	LogOnly      bool // no notification target is configured
}

// targetView is one notification target. The description never contains a
// secret; the engine gets it from the notifier.
type targetView struct {
	Description  string
	CriticalOnly bool   // hears only about critical problems
	LastSentAt   string // empty if nothing was sent since the start
	LastError    string
	LastErrorAt  string
	Templates    string // the user's templates, "built-in", or empty for targets without templates
	// TemplateError says that the last message went out with the built-in
	// template, because a user template failed.
	TemplateError   string
	TemplateErrorAt string

	// The buttons post to MuteURL and UnmuteURL, escaped here so that the
	// template stays simple. A target that is off has MutedSince set.
	MuteURL    string
	UnmuteURL  string
	TestURL    string
	MutedSince string
	Unmuting   bool // switch-on requested, the engine has not finished it yet

	// The result of the last test message, kept apart from real messages.
	LastTestAt            string // empty if no test since the start
	LastTestError         string
	LastTestTemplateError string
	TestRunning           bool
}

type checkView struct {
	Name   string
	Active bool
	Reason string
}

// render writes a page. Pages show cluster state, so browsers must not cache
// them.
func (s *Server) render(w http.ResponseWriter, status int, name string, data page) {
	data.Zone = s.zone().String()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := s.pages[name].ExecuteTemplate(w, "layout", data); err != nil {
		// The status line is already sent; all we can do is log it.
		s.Logger.Error("render page", "page", name, "error", err)
	}
}

// zone is the time zone for all times on the pages. UTC if none is set.
func (s *Server) zone() *time.Location {
	return checks.ZoneOrUTC(s.Location)
}

func (s *Server) serverError(w http.ResponseWriter, what string, err error) {
	s.Logger.Error(what, "error", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// loginPageData is the login page, with the OIDC button if OIDC is on and
// an error text if there is one.
func (s *Server) loginPageData(errorText string) page {
	return page{Title: "Log in", Error: errorText, OIDCName: s.oidcName()}
}

// loginPage shows the login form, or skips it if there is a session already.
func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok, err := s.Sessions.Valid(r); err == nil && ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, http.StatusOK, "login", s.loginPageData(""))
}

// loginSubmit checks the credentials and starts a session. After a login
// the user always lands on the overview; there is no "next" parameter, so
// nobody can be redirected to another site.
func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	client := clientIP(r)
	if !s.Limiter.Attempt(client) {
		// No password check at all, so a blocked client learns nothing.
		s.Logger.Warn("login blocked after too many failures", "client", client)
		s.render(w, http.StatusTooManyRequests, "login", s.loginPageData("Too many failed attempts. Please try again later."))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, formBodyMax)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	username, password := r.PostFormValue("username"), r.PostFormValue("password")

	if !s.Login.Verify(username, password) {
		// What was typed is never logged: people sometimes type their password
		// into the user field.
		s.Logger.Warn("login failed", "client", client)
		s.render(w, http.StatusUnauthorized, "login", s.loginPageData("Invalid username or password."))
		return
	}

	s.Limiter.Succeeded(client)
	if err := s.Sessions.Start(w, r, s.Login.Username, auth.MethodPassword); err != nil {
		s.serverError(w, "start session", err)
		return
	}
	s.Logger.Info("login succeeded", "client", client, "username", s.Login.Username, "method", auth.MethodPassword)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if err := s.Sessions.End(w, r); err != nil {
		s.serverError(w, "end session", err)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// overview lists the problems that are firing, worst first.
func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	records, err := s.Store.OpenRecords(r.Context())
	if err != nil {
		s.serverError(w, "load open findings", err)
		return
	}
	// Pending problems are not shown: they have not lasted long enough to
	// be reported, so listing them here would contradict the mails. Those
	// held back by a down node are the exception: they are known, they just
	// are not reported on their own.
	held := engine.HeldBack(records)
	var firing []store.Record
	for _, rec := range records {
		if rec.State == store.StateFiring {
			firing = append(firing, rec)
		}
	}
	sortProblems(firing)

	now := s.Now()
	downtimeEnds, err := s.downtimeEnds(r.Context(), now)
	if err != nil {
		s.serverError(w, "load downtimes", err)
		return
	}
	data := page{Title: "Overview", Active: "overview", ShowNav: true, Refresh: true}
	for _, rec := range firing {
		view := newProblemView(rec, now, s.zone())
		view.NotifiesOnly, view.NotifiesNobody = s.audience(rec)
		view.DowntimeUntil = downtimeEnds[rec.Key]
		if rec.IsNodeDown() {
			view.HoldsBack = len(held[rec.Object.Name])
		}
		data.Problems = append(data.Problems, view)
		if rec.Severity == checks.Critical {
			data.CriticalCount++
		} else {
			data.WarningCount++
		}
		data.CanAcknowledgeAny = data.CanAcknowledgeAny || view.CanAcknowledge
		data.AcknowledgedAny = data.AcknowledgedAny || view.AcknowledgedAt != ""
	}

	data.HeldBack = heldBackViews(held, now, s.zone())

	status := s.Status()
	data.MutedTargets, err = s.mutedTargets(r.Context(), status.Targets)
	if err != nil {
		s.serverError(w, "load muted targets", err)
		return
	}
	lastRun := status.LastRun
	data.WaitingFirstRun = lastRun.IsZero()
	data.APIProblem = newAPIProblemView(status.APIProblem, now, s.zone())
	data.AllGood = !data.WaitingFirstRun && len(data.Problems) == 0 && len(data.HeldBack) == 0 && data.APIProblem == nil
	if !lastRun.IsZero() {
		data.LastRun = lastRun.In(s.zone()).Format(timeFormat)
		data.LastRunAgo = checks.HumanDuration(now.Sub(lastRun))
	}
	s.render(w, http.StatusOK, "overview", data)
}

// apiProblemView says that what the pages show may be out of date.
type apiProblemView struct {
	Since     string
	Age       string
	Blind     bool   // nothing can be read
	Resources string // what cannot be read, if it is only a part
	Error     string
}

func newAPIProblemView(problem *checks.APIProblem, now time.Time, loc *time.Location) *apiProblemView {
	if problem == nil {
		return nil
	}
	return &apiProblemView{
		Since:     problem.Since.In(loc).Format(timeFormat),
		Age:       checks.HumanDuration(now.Sub(problem.Since)),
		Blind:     problem.Blind,
		Resources: strings.Join(problem.Resources, ", "),
		Error:     problem.Error,
	}
}

// audience returns what the pages say about who hears about a problem: nothing
// if every target does, otherwise the targets that do, or that nobody does.
func (s *Server) audience(rec store.Record) (only string, nobody bool) {
	if s.Audience == nil {
		return "", false
	}
	targets, all := s.Audience(rec)
	switch {
	case all:
		return "", false
	case len(targets) == 0:
		return "", true
	}
	return strings.Join(targets, ", "), false
}

// heldBackViews sorts the held-back problems by node name, and within a node
// like the problems.
func heldBackViews(held map[string][]store.Record, now time.Time, loc *time.Location) []heldBackView {
	var views []heldBackView
	for node, records := range held {
		sortProblems(records)
		view := heldBackView{Node: node}
		for _, rec := range records {
			view.Problems = append(view.Problems, newProblemView(rec, now, loc))
		}
		views = append(views, view)
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Node < views[j].Node })
	return views
}

// newProblemView prepares one firing problem for the overview.
func newProblemView(rec store.Record, now time.Time, loc *time.Location) problemView {
	view := problemView{
		ID:             rec.ID,
		Severity:       string(rec.Severity),
		Object:         rec.Object.Label(),
		Reason:         rec.Reason,
		Message:        rec.Message,
		Since:          rec.FirstSeen.In(loc).Format(timeFormat),
		Age:            checks.HumanDuration(now.Sub(rec.FirstSeen)),
		CanAcknowledge: rec.Severity == checks.Critical && rec.AcknowledgedAt == nil,
	}
	if rec.AcknowledgedAt != nil {
		view.AcknowledgedAt = rec.AcknowledgedAt.In(loc).Format(timeFormat)
	}
	if rec.GoneSince != nil {
		view.GoneSince = rec.GoneSince.In(loc).Format(timeFormat)
		view.GoneAge = checks.HumanDuration(now.Sub(*rec.GoneSince))
	}
	return view
}

// acknowledge marks a firing critical problem as known, which stops its
// reminders until it is resolved. It always returns to the overview: if the
// problem is gone or changed in the meantime, the page shows that.
func (s *Server) acknowledge(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	key, changed, err := s.Store.Acknowledge(r.Context(), id, s.Now())
	if err != nil {
		s.serverError(w, "acknowledge finding", err)
		return
	}
	if changed {
		s.Logger.Info("finding acknowledged", "key", key)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// unacknowledge takes an acknowledgement back, which can bring back reminders
// right away. It also returns to the overview in every case.
func (s *Server) unacknowledge(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	key, changed, err := s.Store.Unacknowledge(r.Context(), id)
	if err != nil {
		s.serverError(w, "remove acknowledgement", err)
		return
	}
	if changed {
		s.Logger.Info("finding acknowledgement removed", "key", key)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// sortProblems puts nodes that are down first, because the problems around
// them are often their consequences, then critical problems, then the
// longest-lasting ones.
func sortProblems(records []store.Record) {
	sort.Slice(records, func(i, j int) bool {
		a, b := records[i], records[j]
		aNode, bNode := a.IsNodeDown(), b.IsNodeDown()
		if aNode != bNode {
			return aNode
		}
		if a.Severity != b.Severity {
			return a.Severity == checks.Critical
		}
		if !a.FirstSeen.Equal(b.FirstSeen) {
			return a.FirstSeen.Before(b.FirstSeen)
		}
		return a.Key < b.Key
	})
}

// history lists resolved problems, optionally for one namespace.
func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	namespace := r.URL.Query().Get("namespace")

	// One more than shown, to know whether the list was cut off.
	records, err := s.Store.Resolved(r.Context(), namespace, historyLimit+1)
	if err != nil {
		s.serverError(w, "load history", err)
		return
	}
	namespaces, err := s.Store.Namespaces(r.Context())
	if err != nil {
		s.serverError(w, "load namespaces", err)
		return
	}
	downtimeEnds, err := s.downtimeEnds(r.Context(), s.Now())
	if err != nil {
		s.serverError(w, "load downtimes", err)
		return
	}

	data := page{
		Title: "History", Active: "history", ShowNav: true, Refresh: true,
		Namespaces: namespaces, Namespace: namespace, Limit: historyLimit,
	}
	if len(records) > historyLimit {
		records, data.Truncated = records[:historyLimit], true
	}
	for _, rec := range records {
		view := historyView{
			ID:            rec.ID,
			Severity:      string(rec.Severity),
			Object:        rec.Object.Label(),
			Reason:        rec.Reason,
			Message:       rec.Message,
			DowntimeUntil: downtimeEnds[rec.Key],
		}
		view.NotifiesOnly, view.NotifiesNobody = s.audience(rec)
		if rec.ResolvedAt != nil {
			view.ResolvedAt = rec.ResolvedAt.In(s.zone()).Format(historyTimeFormat)
			view.Lasted = checks.HumanDuration(rec.ResolvedAt.Sub(rec.FirstSeen))
		}
		data.History = append(data.History, view)
	}
	s.render(w, http.StatusOK, "history", data)
}

// status shows how smokealarm itself is doing.
func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	st := s.Status()
	mutes, err := s.Store.TargetMutes(r.Context())
	if err != nil {
		s.serverError(w, "load target mutes", err)
		return
	}

	view := statusView{
		LastRun:      formatOptionalTime(st.LastRun, s.zone()),
		LastRunError: st.LastRunError,
		APIProblem:   newAPIProblemView(st.APIProblem, s.Now(), s.zone()),
		Targets:      targetViews(st.Targets, mutes, s.zone()),
	}
	view.LogOnly = len(st.Targets) == 1 && st.Targets[0].Name == "log"
	for _, c := range st.Checks {
		view.Checks = append(view.Checks, checkView{Name: c.Name, Active: c.Active, Reason: c.Reason})
	}
	s.render(w, http.StatusOK, "status", page{
		Title: "Status", Active: "status", ShowNav: true, Refresh: true, Status: view,
	})
}

func targetViews(targets []engine.TargetStatus, mutes map[string]store.TargetMute, loc *time.Location) []targetView {
	var views []targetView
	for _, t := range targets {
		escaped := url.PathEscape(t.Name)
		view := targetView{
			MuteURL:         "/targets/" + escaped + "/mute",
			UnmuteURL:       "/targets/" + escaped + "/unmute",
			TestURL:         "/targets/" + escaped + "/test",
			Description:     t.Description,
			CriticalOnly:    t.CriticalOnly,
			LastSentAt:      formatOptionalTime(t.LastSentAt, loc),
			LastError:       t.LastError,
			LastErrorAt:     formatOptionalTime(t.LastErrorAt, loc),
			Templates:       t.Templates,
			TemplateError:   t.TemplateError,
			TemplateErrorAt: formatOptionalTime(t.TemplateErrorAt, loc),

			LastTestAt:            formatOptionalTime(t.LastTestAt, loc),
			LastTestError:         t.LastTestError,
			LastTestTemplateError: t.LastTestTemplateError,
			TestRunning:           t.TestRunning,
		}
		if m, off := mutes[t.Name]; off {
			view.MutedSince = m.MutedAt.In(loc).Format(timeFormat)
			view.Unmuting = m.UnmuteRequestedAt != nil
		}
		views = append(views, view)
	}
	return views
}

// formatOptionalTime is the time in the given zone, or empty for the zero time.
func formatOptionalTime(t time.Time, loc *time.Location) string {
	if t.IsZero() {
		return ""
	}
	return t.In(loc).Format(timeFormat)
}

// clientIP is the address of the peer. X-Forwarded-For is not used because
// any client can forge it. Behind a proxy all clients therefore share one
// limit: five wrong logins by anybody block the login for everybody for up to
// 15 minutes. Sessions keep working. That is fine for a UI that only trusted
// people can reach; docs/security.md says what to do otherwise.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return strings.TrimSpace(r.RemoteAddr)
	}
	return host
}
