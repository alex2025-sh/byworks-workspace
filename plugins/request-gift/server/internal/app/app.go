// Package app wires configuration, storage, platform adapters and the two
// entry points (MCP for the agent, HTTP for the form, callbacks and jobs)
// into one http.Handler.
package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	_ "github.com/go-sql-driver/mysql"

	gr "bywork.internal/plugins/request-gift/giftrequest"
	"bywork.internal/plugins/request-gift/internal/devstub"
	"bywork.internal/plugins/request-gift/internal/httpapi"
	"bywork.internal/plugins/request-gift/internal/mcpserver"
	"bywork.internal/plugins/request-gift/internal/mysqlrepo"
)

type Config struct {
	Addr        string
	Adapters    string // only "dev" exists today
	MySQLDSN    string // empty: in-memory store (dev only)
	AutoMigrate bool
	Auth        httpapi.Auth
	PollBatch   int
	Version     string
}

// ConfigFromEnv reads the configuration. Outside dev mode every secret and
// the database are required.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	c := Config{
		Addr:        def(getenv("LISTEN_ADDR"), ":8080"),
		Adapters:    getenv("PLATFORM_ADAPTERS"),
		MySQLDSN:    getenv("MYSQL_DSN"),
		AutoMigrate: getenv("MYSQL_AUTO_MIGRATE") == "true",
		Auth: httpapi.Auth{
			GatewayToken: getenv("GATEWAY_TOKEN"),
			ITSMToken:    getenv("ITSM_CALLBACK_TOKEN"),
			VIPOpsToken:  getenv("VIPOPS_CALLBACK_TOKEN"),
			JobToken:     getenv("JOB_TOKEN"),
		},
		Version: def(getenv("SERVICE_VERSION"), "dev"),
	}
	if v := getenv("POLL_BATCH"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return c, fmt.Errorf("POLL_BATCH must be a positive integer")
		}
		c.PollBatch = n
	}
	switch c.Adapters {
	case "dev":
		c.Auth.GatewayToken = def(c.Auth.GatewayToken, "dev-gateway")
		c.Auth.ITSMToken = def(c.Auth.ITSMToken, "dev-itsm")
		c.Auth.VIPOpsToken = def(c.Auth.VIPOpsToken, "dev-vipops")
		c.Auth.JobToken = def(c.Auth.JobToken, "dev-job")
	case "":
		return c, errors.New("PLATFORM_ADAPTERS is required; only \"dev\" is implemented so far " +
			"(real adapters for task, vip-profile, gift-history, thresholds, vip-ops and itsm are still to be written)")
	default:
		return c, fmt.Errorf("PLATFORM_ADAPTERS=%q is not implemented yet; only \"dev\" exists", c.Adapters)
	}
	return c, nil
}

func def(v, d string) string {
	if v == "" {
		return d
	}
	return v
}

// App is the assembled service.
type App struct {
	Handler http.Handler
	Service *gr.Service
	DB      *sql.DB // nil when using the in-memory store
}

func (a *App) Close() error {
	if a.DB != nil {
		return a.DB.Close()
	}
	return nil
}

// Build assembles the service from cfg.
func Build(ctx context.Context, cfg Config, log *slog.Logger) (*App, error) {
	a := &App{}
	clock := systemClock{}
	var repo gr.Repository = gr.NewMemRepo()
	if cfg.MySQLDSN != "" {
		db, err := sql.Open("mysql", cfg.MySQLDSN)
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(20)
		db.SetMaxIdleConns(10)
		db.SetConnMaxLifetime(5 * time.Minute)
		pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := db.PingContext(pingCtx); err != nil {
			db.Close()
			return nil, fmt.Errorf("mysql: %w", err)
		}
		if cfg.AutoMigrate {
			if err := mysqlrepo.Migrate(ctx, db); err != nil {
				db.Close()
				return nil, err
			}
		}
		a.DB = db
		repo = mysqlrepo.New(db)
	} else {
		log.Warn("MYSQL_DSN not set: using the in-memory store; data is lost on restart")
	}

	// Only dev adapters exist today (ConfigFromEnv rejects anything else).
	p := devstub.New(clock.Now())
	log.Warn("PLATFORM_ADAPTERS=dev: task, VIP, ITSM and VIP OPS calls go to local stand-ins")

	svc := &gr.Service{
		Cfg:         gr.DefaultConfig(),
		Repo:        repo,
		Tasks:       p.Tasks,
		Schemas:     p.Schemas,
		Eligibility: gr.Eligibility{Profiles: p.Profiles, History: p.History, Config: p.Thresholds},
		ITSM:        p.ITSM,
		VIPOps:      p.VIPOps,
		Clock:       clock,
		IDs:         randomIDs{},
	}
	a.Service = svc

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if a.DB != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := a.DB.PingContext(ctx); err != nil {
				http.Error(w, "mysql unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	(&httpapi.Server{Svc: svc, Auth: cfg.Auth, PollBatch: cfg.PollBatch, Log: log}).Register(mux)

	identify := func(h http.Header) (gr.Actor, string, error) {
		actor, err := httpapi.ActorFromHeaders(cfg.Auth, h)
		return actor, httpapi.TraceID(h), err
	}
	mcpSrv := mcpserver.New(gr.Tools{Svc: svc, Profiles: p.Profiles}, identify, cfg.Version)
	mux.Handle("/mcp", mcpserver.Handler(mcpSrv))

	a.Handler = logRequests(log, mux)
	return a, nil
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

type randomIDs struct{}

func (randomIDs) New() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return "gr-" + hex.EncodeToString(b)
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(s int) { w.status = s; w.ResponseWriter.WriteHeader(s) }
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func logRequests(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			return
		}
		log.Info("http", "method", r.Method, "path", r.URL.Path, "status", sw.status,
			"ms", time.Since(start).Milliseconds(), "trace_id", r.Header.Get(httpapi.HeaderTraceID))
	})
}
