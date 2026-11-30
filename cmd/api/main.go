package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/khaliullov/family-finance/internal/account"
	"github.com/khaliullov/family-finance/internal/analytics"
	"github.com/khaliullov/family-finance/internal/api"
	"github.com/khaliullov/family-finance/internal/auth"
	"github.com/khaliullov/family-finance/internal/categorizer"
	"github.com/khaliullov/family-finance/internal/connector"
	"github.com/khaliullov/family-finance/internal/connector/fixture"
	"github.com/khaliullov/family-finance/internal/connector/tbank"
	"github.com/khaliullov/family-finance/internal/connector/tbank/personal"
	"github.com/khaliullov/family-finance/internal/crypto"
	"github.com/khaliullov/family-finance/internal/database"
	"github.com/khaliullov/family-finance/internal/queue"
	"github.com/khaliullov/family-finance/internal/statement"
	"github.com/khaliullov/family-finance/internal/telegram"
	"github.com/khaliullov/family-finance/internal/transaction"
	"github.com/khaliullov/family-finance/internal/transfermatch"
)

func main() {
	log.Println("[INFO] Starting Family Finance API Server...")

	// 1. Load Authentication Configuration
	authCfg, err := auth.LoadConfigFromEnv()
	if err != nil {
		log.Fatalf("[FATAL] Failed to load authentication configuration: %v", err)
	}

	// 2. Build Database Connection Strings
	appConnStr := getDatabaseConnString()
	workerConnStr, err := getWorkerDatabaseConnString(authCfg.Environment)
	if err != nil {
		log.Fatalf("[FATAL] Worker database configuration error: %v", err)
	}

	// 3. Initialize Independent Database Connection Pools with Fail-Closed Security Validation
	// 3a. API Connection Pool (family_app role)
	appCtx, cancelApp := context.WithTimeout(context.Background(), 10*time.Second)
	appPool, err := database.NewPool(appCtx, appConnStr)
	cancelApp()
	if err != nil {
		log.Fatalf("[FATAL] Failed to initialize secure application database pool (family_app): %v", err)
	}
	defer appPool.Close()
	log.Println("[INFO] Application database pool successfully initialized (family_app role, fail-closed tenant isolation).")

	// 3b. Worker Connection Pool (family_worker role)
	workerCtxTimeout, cancelWorker := context.WithTimeout(context.Background(), 10*time.Second)
	workerPool, err := database.NewWorkerPool(workerCtxTimeout, workerConnStr)
	cancelWorker()
	if err != nil {
		log.Fatalf("[FATAL] Failed to initialize secure worker database pool (family_worker): %v", err)
	}
	defer workerPool.Close()
	log.Println("[INFO] Worker database pool successfully initialized (family_worker role, fail-closed queue/ingestion isolation).")

	// 4. Connectors & Encryption Keys
	var bankCryptoKey []byte
	rawKey := os.Getenv("BANK_ENCRYPTION_KEY")
	if rawKey == "" {
		rawKey = os.Getenv("APP_ENCRYPTION_KEY")
	}
	if rawKey == "" {
		rawKey = os.Getenv("MASTER_KEY")
	}

	if rawKey != "" {
		k, err := crypto.ParseMasterKey(rawKey)
		if err != nil {
			log.Fatalf("[FATAL] Invalid BANK_ENCRYPTION_KEY: %v", err)
		}
		bankCryptoKey = k
	}

	enableTBank := strings.ToLower(os.Getenv("ENABLE_TBANK"))
	if (enableTBank == "true" || enableTBank == "1") && len(bankCryptoKey) != 32 {
		log.Fatalf("[FATAL] ENABLE_TBANK is true but BANK_ENCRYPTION_KEY is missing or invalid")
	}

	registry := connector.NewRegistry()
	registry.Register(fixture.NewFixtureConnector())

	if len(bankCryptoKey) == 32 {
		tbankConn, err := tbank.NewPersonalConnector(tbank.WithCryptoKey(bankCryptoKey))
		if err != nil {
			log.Fatalf("[FATAL] Failed to initialize T-Bank personal connector: %v", err)
		}
		registry.Register(tbankConn)
		log.Println("[INFO] T-Bank personal connector registered successfully.")
	} else {
		log.Println("[WARN] BANK_ENCRYPTION_KEY is not configured; T-Bank personal connector disabled.")
	}

	// 5. Setup Router and Routes (API operations execute strictly through appPool)
	var corsOrigins []string
	if rawOrigins := strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS")); rawOrigins != "" {
		for _, o := range strings.Split(rawOrigins, ",") {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				corsOrigins = append(corsOrigins, trimmed)
			}
		}
	}
	router, err := setupRouter(appPool, authCfg, RouterOptions{
		Registry:       registry,
		CryptoKey:      bankCryptoKey,
		AllowedOrigins: corsOrigins,
	})
	if err != nil {
		log.Fatalf("[FATAL] Failed to initialize router: %v", err)
	}

	// 6. Background Queue Worker (Worker operations execute strictly through workerPool)
	// Initialize Telegram Challenge Router & AuthAttemptStore for interactive OTP flows
	authAttemptStore := personal.NewDBAuthAttemptStore(appPool)
	var tgRouter *telegram.ChallengeRouter
	if tgChatIDStr := os.Getenv("TELEGRAM_ALLOWED_CHAT_ID"); tgChatIDStr != "" {
		var tgChatID int64
		if _, err := fmt.Sscanf(tgChatIDStr, "%d", &tgChatID); err == nil && tgChatID != 0 {
			tgRouter = telegram.NewChallengeRouter(tgChatID, authAttemptStore)
			log.Printf("[INFO] Telegram challenge router initialized for chat ID: %d", tgChatID)
		}
	}
	if tgRouter == nil {
		log.Println("[INFO] TELEGRAM_ALLOWED_CHAT_ID not configured; Telegram interactive auth transport is idle.")
	}

	transactionSvc := transaction.NewService(workerPool, registry)
	if len(bankCryptoKey) == 32 {
		transactionSvc.SetCryptoKey(bankCryptoKey)
	}

	workerCfg := queue.DefaultWorkerConfig()
	worker := queue.NewWorker(workerPool, workerCfg)
	worker.RegisterHandler(queue.JobTypeBankSync, transactionSvc.ProcessBankSyncJob)
	worker.RegisterHandler(queue.JobTypeBankValidation, transactionSvc.ProcessBankValidationJob)

	workerCtx, workerCancel := context.WithCancel(context.Background())
	defer workerCancel()
	worker.Start(workerCtx)
	log.Println("[INFO] Background queue worker successfully started.")

	cleanupScheduler := api.NewIdempotencyCleanupScheduler(
		workerPool,
		api.DefaultIdempotencyCleanupInterval,
		api.DefaultIdempotencyCleanupBatch,
		slog.Default(),
	)
	cleanupScheduler.Start(workerCtx)
	log.Println("[INFO] Bounded expired idempotency key cleanup scheduler successfully started.")

	// 7. Configure HTTP Server with strict timeouts
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	addr := ":" + port

	server := &http.Server{
		Addr:              addr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	// 6. Start Server in Background Goroutine
	serverErr := make(chan error, 1)
	go func() {
		log.Printf("[INFO] Family Finance API listening on %s (Environment: %s)", addr, authCfg.Environment)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	// 7. Graceful Shutdown on SIGINT / SIGTERM
	shutdownSig := make(chan os.Signal, 1)
	signal.Notify(shutdownSig, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-serverErr:
		log.Fatalf("[FATAL] Server failed: %v", err)
	case sig := <-shutdownSig:
		log.Printf("[INFO] Received signal %v; initiating graceful shutdown...", sig)
	}

	// Drain ongoing requests with 10s shutdown timeout
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("[ERROR] Server graceful shutdown error: %v", err)
	} else {
		log.Println("[INFO] HTTP server drained and stopped cleanly.")
	}

	cleanupScheduler.Stop()
	worker.Stop()
	workerCancel()
	log.Println("[INFO] Background worker and cleanup scheduler stopped cleanly.")

	log.Println("[INFO] Server shutdown complete. Goodbye.")
}

func getDatabaseConnString() string {
	if url := os.Getenv("DATABASE_URL"); url != "" {
		return url
	}

	host := os.Getenv("PGHOST")
	if host == "" {
		host = "localhost"
	}
	port := os.Getenv("PGPORT")
	if port == "" {
		port = "5432"
	}
	user := os.Getenv("PGUSER")
	if user == "" {
		user = "family_app"
	}
	pass := os.Getenv("PGPASSWORD")
	if pass == "" {
		pass = "app_secret_placeholder"
	}
	db := os.Getenv("PGDATABASE")
	if db == "" {
		db = "family_finance"
	}
	sslMode := os.Getenv("PGSSLMODE")
	if sslMode == "" {
		sslMode = "disable"
	}

	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		user, pass, host, port, db, sslMode)
}

func getWorkerDatabaseConnString(env string) (string, error) {
	if url := os.Getenv("WORKER_DATABASE_URL"); url != "" {
		return url, nil
	}

	normEnv := strings.ToLower(strings.TrimSpace(env))
	if normEnv == "production" || normEnv == "prod" {
		return "", errors.New("mandatory WORKER_DATABASE_URL environment variable is missing in production environment")
	}

	host := os.Getenv("WORKER_PGHOST")
	if host == "" {
		host = os.Getenv("PGHOST")
	}
	if host == "" {
		host = "localhost"
	}

	port := os.Getenv("WORKER_PGPORT")
	if port == "" {
		port = os.Getenv("PGPORT")
	}
	if port == "" {
		port = "5432"
	}

	user := os.Getenv("WORKER_PGUSER")
	if user == "" {
		user = "family_worker"
	}

	pass := os.Getenv("WORKER_PGPASSWORD")
	if pass == "" {
		pass = "worker_secret_placeholder"
	}

	db := os.Getenv("WORKER_PGDATABASE")
	if db == "" {
		db = os.Getenv("PGDATABASE")
	}
	if db == "" {
		db = "family_finance"
	}

	sslMode := os.Getenv("WORKER_PGSSLMODE")
	if sslMode == "" {
		sslMode = os.Getenv("PGSSLMODE")
	}
	if sslMode == "" {
		sslMode = "disable"
	}

	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		user, pass, host, port, db, sslMode), nil
}

// RouterOptions holds optional dependencies for the HTTP router.
type RouterOptions struct {
	Registry       *connector.Registry
	CryptoKey      []byte
	Logger         *slog.Logger
	AllowedOrigins []string
	RequestTimeout time.Duration
}

func setupRouter(pool *pgxpool.Pool, authCfg *auth.Config, opts ...RouterOptions) (http.Handler, error) {
	mux := http.NewServeMux()

	var opt RouterOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.RequestTimeout <= 0 {
		opt.RequestTimeout = 25 * time.Second
	}

	// 1. Legacy Root Health and Readiness Endpoints (preserved for backward compatibility)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "UP",
			"service": "family-finance-api",
		})
	})

	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()

		if pool == nil || pool.Ping(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status":   "UNAVAILABLE",
				"database": "DOWN",
			})
			return
		}

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":   "READY",
			"database": "UP",
		})
	})

	// 2. Wire Dependencies
	jwtMgr, err := auth.NewJWTManagerWithLeeway(authCfg.JWTSecret, authCfg.AccessTokenTTL, authCfg.ClockSkew)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize JWT manager: %w", err)
	}

	authRepo := auth.NewRepository(pool)
	authSvc := auth.NewService(authRepo, jwtMgr)
	authHandler := auth.NewHandlerWithRateLimiter(authSvc, nil, authCfg.RateLimits, authCfg.TrustedProxies...)

	accountRepo := account.NewRepository(pool)
	accountSvc := account.NewService(accountRepo)
	accountHandler := account.NewHandler(accountSvc)

	// 3. Bank Connection Routes (API enqueues jobs via family_app pool)
	transactionHandler := transaction.NewHandler(pool, nil)
	if opt.Registry != nil {
		transactionHandler.SetRegistry(opt.Registry)
	}
	if len(opt.CryptoKey) == 32 {
		transactionHandler.SetCryptoKey(opt.CryptoKey)
	}

	// 4. Statement Ingestion Routes
	statementParsers := statement.NewDefaultParserRegistry()
	var statementCryptoKey []byte
	if len(opt.CryptoKey) == 32 {
		statementCryptoKey = opt.CryptoKey
	}
	statementSvc := statement.NewService(pool, statementCryptoKey, statementParsers)
	statementHandler := statement.NewHandler(statementSvc)

	// 5. Stage 4.0 & 4.2 Versioned API Routes (Health/Readiness + Read-Only Financial & Analytics Surfaces)
	var pinger api.DBPinger
	if pool != nil {
		pinger = pool
	}
	categoryReader := api.NewPostgresCategoryReader(pool)
	categorizerSvc := categorizer.NewService(pool)
	transferMatchSvc := transfermatch.NewService(pool, transfermatch.DefaultConfig())
	v1Handler := api.NewHandler(pinger, categoryReader, categorizerSvc, transferMatchSvc)

	analyticsSvc := analytics.NewService(pool)
	cursorCodec := api.NewSignedCursorCodec(authCfg.JWTSecret)
	readHandler := api.NewReadHandler(analyticsSvc, cursorCodec)

	// Stage 4.3 Financial Mutation & Persistent Idempotency Routes
	idempStore := api.NewIdempotencyStore(pool, api.DefaultIdempotencyTTL)
	mutationSvc := api.NewMutationService(pool, categorizerSvc, transferMatchSvc)
	mutationHandler := api.NewMutationHandler(mutationSvc, idempStore)

	// 6. Register Domain Routes Protected by AuthMiddleware
	authMw := auth.AuthMiddleware(jwtMgr, authRepo)

	v1Handler.RegisterRoutes(mux, authMw)
	readHandler.RegisterRoutes(mux, authMw)
	mutationHandler.RegisterRoutes(mux, authMw)
	authHandler.RegisterRoutes(mux, authMw)
	accountHandler.RegisterRoutes(mux, authMw)
	transactionHandler.RegisterRoutes(mux, authMw)
	statementHandler.RegisterRoutes(mux, authMw)

	// 7. Apply Stage 4.0 HTTP Security & Observability Middleware Chain
	return api.Chain(
		mux,
		api.RequestIDMiddleware,
		api.RecoveryMiddleware(opt.Logger),
		api.SecurityHeadersMiddleware,
		api.CORSMiddleware(opt.AllowedOrigins),
		api.RequestLoggingMiddleware(opt.Logger),
		api.TimeoutMiddleware(opt.RequestTimeout),
	), nil
}
