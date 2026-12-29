package control

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/william-lbn/control-plane/api/internal/aigateway"
)

//go:embed migrations/*.sql
var migrations embed.FS

type server struct {
	computeStartupBudget time.Duration
	birthRanges          birthRangeCache
	db                   *pgxpool.Pool
	kube                 *kubeClient
	logger               *slog.Logger
	idempotencyKey       []byte
	proxyHost            string
	proxyPort            string
	secureCookies        bool
	backendKeys          *backendKeyring
	processRole          processRole
	serviceProbePolicy   serviceProbePolicy
	storage              *storageBlobs
	functions            *functionsPlatform
	ai                   *aigateway.Config
	aiProviders          *aiProviderSettings
	consoleOIDC          *consoleOIDCSettings
	platform             *platformPolicy
	billing              *billingSettings
	functionSlotsOnce    sync.Once
	functionSlots        chan struct{}
	realtime             *realtimeRuntime
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return prefix + hex.EncodeToString(b[:])
}

func migrate(ctx context.Context, db *pgxpool.Pool) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(794210026)"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
        version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	// 先校验完整登记表，不能先执行一半DDL再发现另一个同号文件被跳过。
	var migrationNames []string
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".sql" {
			migrationNames = append(migrationNames, entry.Name())
		}
	}
	if err := validateMigrationRegistry(migrationNames); err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".sql" {
			continue
		}
		version, err := strconv.Atoi(strings.SplitN(entry.Name(), "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration filename: %w", err)
		}
		var exists bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)", version).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		b, err := migrations.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return err
		}
		// PostgreSQL parses the complete script, including dollar-quoted
		// functions and semicolons in literals. Do not split SQL ourselves.
		if _, err = tx.Exec(ctx, string(b), pgx.QueryExecModeSimpleProtocol); err != nil {
			return fmt.Errorf("migration %s: %w", entry.Name(), err)
		}
		if _, err = tx.Exec(ctx, "INSERT INTO schema_migrations(version) VALUES($1)", version); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func Run(ctx context.Context) error {
	role, err := parseProcessRole(env("NEON_CONTROL_PROCESS_ROLE", "all"))
	if err != nil {
		return err
	}
	return runProcess(ctx, role)
}

// RunWorker starts controllers and private health endpoints, never the public
// control API. Keep the compatibility Run entry point for explicit lab profiles.
func RunWorker(ctx context.Context) error {
	return runProcess(ctx, roleWorker)
}

func runProcess(ctx context.Context, role processRole) error {
	if _, err := internalServiceSOCKS5(); err != nil {
		return err
	}
	if err := validateS3Config(); err != nil {
		return err
	}
	if err := validateFunctionPublicOrigin(); err != nil {
		return err
	}
	startup, err := parseComputeStartupBudget(os.Getenv(computeStartupBudgetEnv))
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if _, err := sqlConnectTimeout(); err != nil {
		return err
	}
	if !regexp.MustCompile(`^[a-z0-9][a-z0-9.:/_-]*@sha256:[a-f0-9]{64}$`).MatchString(vmComputeImage()) {
		return errors.New("NEON_VM_COMPUTE_IMAGE must be an image pinned by sha256 digest")
	}
	if err := configureStorageCapacity(); err != nil {
		return err
	}
	databaseURL := os.Getenv("NEON_V2_DATABASE_URL")
	if databaseURL == "" {
		return errors.New("NEON_V2_DATABASE_URL is required")
	}
	db, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("database config: %w", err)
	}
	defer db.Close()
	if err := db.Ping(ctx); err != nil {
		return fmt.Errorf("database unavailable: %w", err)
	}
	if err := migrate(ctx, db); err != nil {
		return fmt.Errorf("migration failed: %w", err)
	}
	kube, err := newKubeClient()
	if err != nil {
		return fmt.Errorf("kubernetes config: %w", err)
	}
	s := &server{db: db, kube: kube, logger: logger, processRole: role, computeStartupBudget: startup,
		proxyHost:     env("NEON_PROXY_HOST", "192.168.146.100"),
		proxyPort:     env("NEON_PROXY_PORT", "30432"),
		secureCookies: os.Getenv("NEON_COOKIE_SECURE") == "true"}
	s.backendKeys, err = loadBackendKeyring()
	if err != nil {
		return err
	}
	if role != roleWorker {
		s.platform, err = loadPlatformPolicy()
		if err != nil {
			return err
		}
		s.consoleOIDC, err = loadConsoleOIDCSettings(s.secureCookies)
		if err != nil {
			return err
		}
		if s.consoleOIDC != nil && s.backendKeys == nil {
			return errors.New("Console OIDC requires versioned Backend encryption keys")
		}
	}
	s.ai, err = loadAIConfig()
	if err != nil {
		return err
	}
	s.aiProviders, err = loadAIProviderSettings(role != roleAPI)
	if err != nil {
		return err
	}
	s.storage, err = loadStorageBlobs()
	if err != nil {
		return err
	}
	if err = s.configureStorageGC(); err != nil {
		return err
	}
	defer s.closeStorageGC()
	s.functions, err = loadFunctionsPlatform(role)
	if err != nil {
		return err
	}
	if s.functions != nil && s.storage == nil {
		return errFunctionsPlatform
	}
	if role != roleWorker && s3Origin() != "" && (s.storage == nil || s.backendKeys == nil) {
		return errors.New("S3 requires product Object Storage and versioned Backend credential keys")
	}
	if creationEnabled() || s.backendKeys != nil {
		path := os.Getenv("NEON_V2_IDEMPOTENCY_KEY_FILE")
		if path == "" {
			return errors.New("NEON_V2_IDEMPOTENCY_KEY_FILE is required when creation is enabled")
		}
		encoded, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("idempotency key unavailable: %w", err)
		}
		s.idempotencyKey, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
		if err != nil || len(s.idempotencyKey) < 32 {
			return errors.New("idempotency key must be base64 of at least 32 random bytes")
		}
	}
	if role != roleWorker {
		s.serviceProbePolicy, err = parseServiceProbePolicy(os.Getenv(serviceProbeThresholdEnv))
		if err != nil {
			return err
		}
		s.billing, err = loadBillingSettings()
		if err != nil {
			return err
		}
		if s.billing != nil && (s.backendKeys == nil || len(s.idempotencyKey) < 32) {
			return errors.New("billing requires versioned encryption and persistent receipt keys")
		}
		if err := s.bootstrapAdmin(ctx); err != nil {
			return fmt.Errorf("admin bootstrap: %w", err)
		}
		if err := s.seedLab(ctx); err != nil {
			return fmt.Errorf("lab seed failed: %w", err)
		}
	}
	processCtx, cancelProcess := context.WithCancel(ctx)
	defer cancelProcess()
	if role != roleWorker {
		if err := s.configureRealtime(processCtx); err != nil {
			return err
		}
	}
	if role != roleWorker && s.billing != nil {
		go s.runBilling(processCtx)
	}
	controllerDone := make(chan error, 1)
	leadership := &controllerState{}
	if role != roleAPI {
		go func() { controllerDone <- s.runLeaderControllers(processCtx, role, leadership) }()
	}
	var handler http.Handler
	addr := env("NEON_V2_BIND", "127.0.0.1:8788")
	if role == roleWorker {
		addr = env("NEON_WORKER_BIND", "127.0.0.1:8789")
		handler = s.workerHealthHandler(leadership)
	} else {
		handler = s.middleware(s.withStorageGatewayRoutes(s.routes()))
	}
	httpServer := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 195 * time.Second, IdleTimeout: 60 * time.Second}
	errCh := make(chan error, 5)
	var sqlWakeHTTP *http.Server
	wakeEnabled, err := sqlWakeConfigured()
	if err != nil {
		return err
	}
	if wakeEnabled {
		sqlWakeHTTP, err = s.newSQLWakeBrokerServer()
		if err != nil {
			return err
		}
	}
	var functionEdgeBroker *http.Server
	if role != roleWorker && s.functions != nil && functionEdgeEnabled() {
		functionEdgeBroker, err = s.newFunctionEdgeBrokerServer()
		if err != nil {
			return err
		}
	}
	var storageHTTP *http.Server
	privateStorageTLS := os.Getenv("NEON_STORAGE_LISTENER_TLS_DIR") != ""
	if role != roleWorker && (s3Origin() != "" || privateStorageTLS) && env("NEON_S3_LISTENER_ENABLED", "true") == "true" {
		storageHTTP = &http.Server{Addr: env("NEON_S3_BIND", ":8793"), Handler: s.s3Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 150 * time.Second, WriteTimeout: 155 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
		if privateStorageTLS {
			storageHTTP.Handler = s.storageGatewayHandler()
		}
		go func() { errCh <- serveStorageData(storageHTTP) }()
	}
	var functionsHTTP *http.Server
	if role != roleWorker && s.functions != nil && functionPublicOrigin() != "" && !functionEdgeEnabled() {
		functionsHTTP = &http.Server{Addr: env("NEON_FUNCTIONS_PUBLIC_BIND", ":8792"), Handler: s.functionPublicHandler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
		go func() { errCh <- functionsHTTP.ListenAndServe() }()
	}
	if functionEdgeBroker != nil {
		go func() { errCh <- functionEdgeBroker.ListenAndServeTLS("", "") }()
	}
	if sqlWakeHTTP != nil {
		go func() { errCh <- sqlWakeHTTP.ListenAndServeTLS("", "") }()
	}
	if role == roleWorker && s.functions != nil {
		go func() { errCh <- s.serveFunctionArtifacts(processCtx, leadership) }()
		go s.runFunctionResourceMeter(processCtx)
	}
	go func() {
		logger.Info("control process listening", "address", addr, "role", role)
		errCh <- httpServer.ListenAndServe()
	}()
	var processErr error
	controllersFinished := false
	select {
	case <-ctx.Done():
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			processErr = fmt.Errorf("http server stopped: %w", err)
		}
	case processErr = <-controllerDone:
		controllersFinished = true
	}
	cancelProcess()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if sqlWakeHTTP != nil {
		if err := sqlWakeHTTP.Shutdown(shutdownCtx); err != nil {
			sqlWakeHTTP.Close()
		}
	}
	if storageHTTP != nil {
		if err := storageHTTP.Shutdown(shutdownCtx); err != nil {
			storageHTTP.Close()
		}
	}
	if functionsHTTP != nil {
		if err := functionsHTTP.Shutdown(shutdownCtx); err != nil {
			functionsHTTP.Close()
		}
	}
	if functionEdgeBroker != nil {
		if err := functionEdgeBroker.Shutdown(shutdownCtx); err != nil {
			functionEdgeBroker.Close()
		}
	}
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if role != roleAPI && !controllersFinished {
		select {
		case err := <-controllerDone:
			if processErr == nil {
				processErr = err
			}
		case <-shutdownCtx.Done():
			return errors.New("controller shutdown deadline exceeded")
		}
	}
	return processErr
}

func jsonResponse(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
	Retryable bool   `json:"retryable"`
}

func fail(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	jsonResponse(w, status, apiError{code, message, requestID(r), status == 423 || status == 429 || status == 503})
}

type contextKey string

const requestIDKey contextKey = "request-id"
const userKey contextKey = "user"

func requestID(r *http.Request) string {
	id, _ := r.Context().Value(requestIDKey).(string)
	return id
}

func (s *server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-ID")
		if len(id) < 8 || len(id) > 128 {
			id = newID("req_")
		}
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey, id))
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", functionConsoleCSP())
		next.ServeHTTP(w, r)
	})
}
