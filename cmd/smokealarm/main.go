// Command smokealarm watches a Kubernetes cluster and reports what is broken.
// main() only wires the parts together; the logic lives in internal/.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"
	_ "time/tzdata" // CronJob time zones must work in the distroless image, which has no zoneinfo

	"github.com/gagaschu/smokealarm/internal/auth"
	"github.com/gagaschu/smokealarm/internal/checks"
	"github.com/gagaschu/smokealarm/internal/config"
	"github.com/gagaschu/smokealarm/internal/engine"
	"github.com/gagaschu/smokealarm/internal/kube"
	"github.com/gagaschu/smokealarm/internal/notify"
	"github.com/gagaschu/smokealarm/internal/store"
	"github.com/gagaschu/smokealarm/internal/web"
)

// shutdownTimeout is how long the HTTP server gets to finish open requests and
// the engine gets to finish its current run.
const shutdownTimeout = 5 * time.Second

func main() {
	// Subcommands run before the configuration is loaded, so they work
	// without any SMOKEALARM_* variables.
	var err error
	if len(os.Args) > 1 {
		err = runCommand(os.Args[1:], os.Stdin, os.Stdout)
	} else {
		err = run()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "smokealarm:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	logger := newLogger(cfg.LogFormat, cfg.LogLevel)
	if !cfg.CookieSecure {
		logger.Warn("session cookie is not marked Secure; only do this for local development over plain HTTP")
	}

	enabledChecks, err := checks.Select(cfg.DisabledChecks)
	if err != nil {
		return fmt.Errorf("select checks: %w", err)
	}
	logger.Info("checks selected", "enabled", len(enabledChecks), "disabled", cfg.DisabledChecks)
	// Before anything talks to the cluster, so a broken template stops the
	// start at once, with the file and the line.
	templates, err := notify.LoadTemplates(cfg.TemplateDir, logger)
	if err != nil {
		return fmt.Errorf("load message templates from %s: %w", cfg.TemplateDir, err)
	}

	// Stop cleanly on Ctrl-C locally and on SIGTERM from Kubernetes.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.Open(cfg.DBPath, time.Now)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			logger.Error("close store", "error", err)
		}
	}()

	clients, err := kube.NewClients(cfg.KubeContext)
	if err != nil {
		return fmt.Errorf("create clients: %w", err)
	}
	// Which cluster is watched, so a wrong context shows at once. Host is only
	// the address of the API server, never a credential.
	logger.Info("connected to the Kubernetes API", "source", clients.Source, "server", clients.Config.Host)
	activeChecks, unavailable, features, err := chooseChecks(ctx, logger, clients, enabledChecks)
	if err != nil {
		return err
	}

	// Without pvc-usage no kubelet is asked, so no client is built either.
	var kubeletClient *http.Client
	if hasCheck(activeChecks, checks.PVCUsageCheck) {
		kubeletClient, err = kube.NewKubeletClient(clients.Config, cfg.KubeletCAFile)
		if err != nil {
			return fmt.Errorf("create kubelet client: %w", err)
		}
	}
	cluster, err := kube.New(clients.Kube, clients.Dynamic, kube.Options{
		Features:      features,
		KubeletClient: kubeletClient,
		APIProbe:      kube.APIProbe(clients.Kube),
	}, logger)
	if err != nil {
		return fmt.Errorf("create cluster: %w", err)
	}

	notifiers := newNotifiers(cfg, logger, notify.NewHTTPClient(), time.Now, templates)
	for _, file := range unusedTemplates(notifiers, templates) {
		logger.Warn("message template not used by any configured target", "file", file)
	}
	minSeverity := minSeverities(notifiers, cfg.CriticalOnly)
	if err := syncTargets(ctx, logger, db, notifiers, minSeverity); err != nil {
		return err
	}
	loop := newEngine(cfg, logger, cluster, db, activeChecks, unavailable, notifiers, minSeverity)
	loop.TemplateFiles = templateFiles(notifiers, templates)
	handler, err := newHandler(cfg, logger, cluster, db, loop)
	if err != nil {
		return fmt.Errorf("create web handler: %w", err)
	}

	// Start the web server before waiting for the caches, so /healthz
	// answers while the caches fill and /readyz can report 503.
	server := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("http server listening", "addr", cfg.ListenAddr)
		serverErr <- server.ListenAndServe()
	}()

	cluster.Start(ctx)
	if err := cluster.WaitForSync(ctx); err != nil {
		return fmt.Errorf("wait for informer caches: %w", err)
	}
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		loop.Run(ctx)
	}()

	select {
	case err := <-serverErr:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
		logger.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shut down http server: %w", err)
	}

	// A run that is sending a message must get the chance to finish and to
	// remember that it did, or the message goes out again after the restart.
	select {
	case <-loopDone:
	case <-shutdownCtx.Done():
		logger.Warn("check run did not finish in time, a message may be sent twice after the restart")
	}
	return nil
}

// chooseChecks decides which of the enabled checks can run in this cluster.
// A check that needs an optional CRD runs only if the CRD is installed and the
// service account may read it; otherwise it is skipped, and the status page
// shows why. The returned features are exactly the ones the active checks
// need, so no informer is started for anything else.
func chooseChecks(ctx context.Context, logger *slog.Logger, clients kube.Clients,
	enabled []checks.Check) ([]checks.Check, []engine.SkippedCheck, kube.Features, error) {
	features, notUsable, err := kube.DetectFeatures(ctx, clients.Kube, clients.Dynamic, requirements(enabled))
	if err != nil {
		return nil, nil, kube.Features{}, fmt.Errorf("detect optional features: %w", err)
	}
	logger.Info("optional cluster features in use", "cert-manager", features.CertManager, "argocd", features.ArgoCD)

	active, unavailable := splitByFeatures(enabled, notUsable)
	for _, c := range unavailable {
		logger.Info("check skipped", "check", c.Name, "reason", c.Reason)
	}
	return active, unavailable, features, nil
}

// requirements lists the optional cluster features that the checks need, each
// once.
func requirements(enabled []checks.Check) []string {
	var names []string
	for _, c := range enabled {
		if c.Requires != "" && !slices.Contains(names, c.Requires) {
			names = append(names, c.Requires)
		}
	}
	return names
}

// splitByFeatures separates the checks that can run from those whose optional
// feature is not usable. notUsable maps a checks.Requires* name to the reason;
// the skipped checks get that reason. Without permission we cannot see the
// objects, so the problems we know of must stay open: they may still exist.
func splitByFeatures(enabled []checks.Check, notUsable map[string]kube.Unusable) ([]checks.Check, []engine.SkippedCheck) {
	var active []checks.Check
	var unavailable []engine.SkippedCheck
	for _, c := range enabled {
		if problem, found := notUsable[c.Requires]; found {
			unavailable = append(unavailable, engine.SkippedCheck{
				Name:         c.Name,
				Reason:       problem.Reason,
				KeepProblems: problem.MissingPermission,
			})
			continue
		}
		active = append(active, c)
	}
	return active, unavailable
}

// hasCheck reports whether a check with that name is in the list.
func hasCheck(list []checks.Check, name string) bool {
	for _, c := range list {
		if c.Name == name {
			return true
		}
	}
	return false
}

// newEngine wires the main loop. It is created before the web server because
// the status page reads from it, but it only starts running after the
// informer caches are synced.
func newEngine(cfg config.Config, logger *slog.Logger, cluster *kube.Cluster, db *store.Store,
	enabled []checks.Check, unavailable []engine.SkippedCheck, notifiers []notify.Notifier,
	minSeverity map[string]checks.Severity) *engine.Engine {
	skipped := slices.Clone(unavailable)
	for _, name := range cfg.DisabledChecks {
		skipped = append(skipped, engine.SkippedCheck{Name: name, Reason: "disabled by SMOKEALARM_DISABLED_CHECKS"})
	}
	return &engine.Engine{
		Snapshot: cluster.BuildSnapshot,
		Checks:   enabled,
		Options: checks.Options{
			RestartThreshold:  cfg.RestartThreshold,
			PodPendingAfter:   cfg.PodPendingAfter,
			PVCPendingAfter:   cfg.PVCPendingAfter,
			CronJobGrace:      cfg.CronJobGrace,
			CronJobTimeZone:   cfg.CronJobTimeZone,
			IgnoredNamespaces: cfg.IgnoreNamespaces,
			Location:          cfg.Location,
		},
		Interval:               cfg.CheckInterval,
		AlertAfter:             cfg.AlertAfter,
		ResolveAfter:           cfg.ResolveAfter,
		CriticalRepeatInterval: cfg.CriticalRepeatInterval,
		Retention:              cfg.Retention,
		SkippedChecks:          skipped,
		Store:                  db,
		Notifiers:              notifiers,
		MinSeverity:            minSeverity,
		BaseURL:                cfg.BaseURL,
		Location:               cfg.Location,
		Now:                    time.Now,
		Logger:                 logger,
	}
}

// newHandler wires the web UI with login, sessions and the probes. Ready
// means: informer caches synced and database reachable.
func newHandler(cfg config.Config, logger *slog.Logger, cluster *kube.Cluster, db *store.Store, loop *engine.Engine) (http.Handler, error) {
	server := &web.Server{
		Ready: func(ctx context.Context) error {
			if err := cluster.Ready(); err != nil {
				return err
			}
			return db.Ping(ctx)
		},
		Store: db,
		Login: auth.PasswordLogin{Username: cfg.AdminUser, Hash: []byte(cfg.AdminPasswordHash)},
		Sessions: &auth.Sessions{
			Store:        db,
			TTL:          cfg.SessionTTL,
			SecureCookie: cfg.CookieSecure,
			Now:          time.Now,
			Credentials:  auth.CredentialsFingerprint(cfg.AdminUser, cfg.AdminPasswordHash),
		},
		Limiter:  &auth.RateLimiter{Now: time.Now},
		Status:   loop.Status,
		Audience: loop.Audience,
		SendTest: loop.SendTest,
		Now:      time.Now,
		Logger:   logger,
		Location: cfg.Location,
	}
	if cfg.OIDC.Enabled() {
		login, err := newOIDC(cfg, logger)
		if err != nil {
			return nil, err
		}
		server.OIDC, server.OIDCName = login, cfg.OIDC.Name
		server.Sessions.OIDCCredentials = oidcFingerprint(cfg.OIDC)
	}
	return server.Handler()
}

// newLogger builds the slog logger. "auto" means JSON inside a cluster (easy
// for log collectors) and readable text when run locally.
func newLogger(format, level string) *slog.Logger {
	var lvl slog.Level
	// The level was validated by config.Load, so the error cannot happen.
	_ = lvl.UnmarshalText([]byte(level))
	opts := &slog.HandlerOptions{Level: lvl}

	if format == "auto" {
		format = "text"
		if os.Getenv("KUBERNETES_SERVICE_HOST") != "" {
			format = "json"
		}
	}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}
