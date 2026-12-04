package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/datum-cloud/scorecard/internal/auth"
	"github.com/datum-cloud/scorecard/internal/collect"
	"github.com/datum-cloud/scorecard/internal/mcp"
	"github.com/datum-cloud/scorecard/internal/scheduler"
	"github.com/datum-cloud/scorecard/internal/store"
	"github.com/datum-cloud/scorecard/internal/web"
)

var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Serve the platform scorecard and refresh it weekly",
	Long: `Serve the platform scorecard web UI, store results in SQLite, and refresh
completed weeks every Monday at 06:00 UTC.

Environment:
  SCORECARD_LISTEN                  listen address (default [::]:8080)
  SCORECARD_DB                      SQLite path (default /data/scorecard.db)
  SCORECARD_FIRST_WEEK              first scorecard Monday, YYYY-MM-DD (default 2026-10-05)
  SCORECARD_WEEKS                   weeks shown (default 13)
  SCORECARD_MCP_URL, SCORECARD_MCP_GRAFANA_URL, SCORECARD_MCP_API_KEY,
  SCORECARD_BILLING_TABLE, SCORECARD_BILLING_DATASOURCE_UID  see "scorecard platform"
  SCORECARD_SESSION_KEY, OIDC_ISSUER_URL, OIDC_CLIENT_ID, OIDC_CLIENT_SECRET,
  OIDC_REDIRECT_URL, SCORECARD_ALLOWED_EMAIL_DOMAIN               sign-in
  SCORECARD_AUTH_DISABLED=1         skip sign-in, loopback listeners only`,
	Args: cobra.NoArgs,
	RunE: runServe,
}

func init() {
	rootCmd.AddCommand(serveCmd)
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func runServe(cmd *cobra.Command, _ []string) error {
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))

	listen := envOr("SCORECARD_LISTEN", "[::]:8080")
	first, err := time.Parse("2006-01-02", envOr("SCORECARD_FIRST_WEEK", "2026-10-05"))
	if err != nil {
		return fmt.Errorf("SCORECARD_FIRST_WEEK: %w", err)
	}
	var weeks int
	if _, err := fmt.Sscanf(envOr("SCORECARD_WEEKS", "13"), "%d", &weeks); err != nil || weeks < 1 {
		return fmt.Errorf("SCORECARD_WEEKS must be a positive integer")
	}

	metricsURL := os.Getenv("SCORECARD_MCP_URL")
	grafanaURL := os.Getenv("SCORECARD_MCP_GRAFANA_URL")
	apiKey := os.Getenv("SCORECARD_MCP_API_KEY")
	if metricsURL == "" || grafanaURL == "" || apiKey == "" {
		return fmt.Errorf("SCORECARD_MCP_URL, SCORECARD_MCP_GRAFANA_URL and SCORECARD_MCP_API_KEY must be set")
	}
	metrics := mcp.New(metricsURL, apiKey, []string{mcp.VictoriaMetricsQueryTool})
	grafana := mcp.New(grafanaURL, apiKey, []string{mcp.GrafanaAPIRequestTool})
	collectors := collect.All(metrics, collect.Config{
		Grafana:              grafana,
		BillingTable:         os.Getenv("SCORECARD_BILLING_TABLE"),
		BillingDatasourceUID: os.Getenv("SCORECARD_BILLING_DATASOURCE_UID"),
	})

	st, err := store.OpenSQLite(envOr("SCORECARD_DB", "/data/scorecard.db"))
	if err != nil {
		return err
	}
	defer st.Close()

	authn, err := auth.FromEnv(ctx, os.Getenv, listen)
	if err != nil {
		return err
	}

	base, cancelBase := context.WithCancel(context.Background())
	defer cancelBase()

	sched := scheduler.New(st, collectors, scheduler.Options{FirstWeek: first, Weeks: weeks, Logger: logger})
	handler, err := web.New(web.Config{
		Store:       st,
		Definitions: collect.Definitions(),
		Refresher:   sched,
		FirstWeek:   first,
		Weeks:       weeks,
		Auth:        authn,
	})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return base },
	}
	schedDone := make(chan error, 1)
	go func() { schedDone <- sched.Run(base) }()
	serveErr := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", listen)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	var runErr error
	var schedErr error
	schedFinished := false
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		runErr = err
	case schedErr = <-schedDone:
		schedFinished = true
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	shutdownErr := srv.Shutdown(shutdownCtx)

	if !schedFinished {
		cancelBase()
		schedErr = <-schedDone
	}
	if errors.Is(shutdownErr, context.DeadlineExceeded) {
		logger.Warn("shutdown timed out; in-flight requests were cancelled", "err", shutdownErr)
	} else if shutdownErr != nil {
		return errors.Join(runErr, schedErr, shutdownErr)
	}
	if schedErr != nil && !errors.Is(schedErr, context.Canceled) {
		return errors.Join(runErr, schedErr)
	}
	return runErr
}
