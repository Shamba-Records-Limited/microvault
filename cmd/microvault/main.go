package main

import (
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/Shamba-Records-Limited/microvault/pkg/alerts"
	"github.com/Shamba-Records-Limited/microvault/pkg/keys/keyring"
	"github.com/Shamba-Records-Limited/microvault/pkg/telemetry"

	_ "github.com/Shamba-Records-Limited/microvault/cmd/microvault/docs"

	swagger "github.com/gofiber/contrib/v3/swaggo"
	"github.com/gofiber/fiber/v3"
	_ "github.com/joho/godotenv/autoload"

	routes "github.com/Shamba-Records-Limited/microvault/internal/core/pkg/routes"
	"github.com/Shamba-Records-Limited/microvault/pkg/account"
	"github.com/Shamba-Records-Limited/microvault/pkg/auth"
	"github.com/Shamba-Records-Limited/microvault/pkg/config"
	"github.com/Shamba-Records-Limited/microvault/pkg/controllers"
	"github.com/Shamba-Records-Limited/microvault/pkg/health"
	"github.com/Shamba-Records-Limited/microvault/pkg/logging"
	"github.com/Shamba-Records-Limited/microvault/pkg/middleware"
	"github.com/Shamba-Records-Limited/microvault/pkg/mobile/mobilesasa"
	"github.com/Shamba-Records-Limited/microvault/pkg/mobile/sms"
	smsAfrica "github.com/Shamba-Records-Limited/microvault/pkg/mobile/sms/providers/africastalking"
	smsMobileSasa "github.com/Shamba-Records-Limited/microvault/pkg/mobile/sms/providers/mobilesasa"
	"github.com/Shamba-Records-Limited/microvault/pkg/mobile/ussd"
	ussdadapters "github.com/Shamba-Records-Limited/microvault/pkg/mobile/ussd/adapters"
	ussdAfrica "github.com/Shamba-Records-Limited/microvault/pkg/mobile/ussd/providers/africastalking"
	ussdMobileSasa "github.com/Shamba-Records-Limited/microvault/pkg/mobile/ussd/providers/mobilesasa"
	mvnotifications "github.com/Shamba-Records-Limited/microvault/pkg/notifications"
	"github.com/Shamba-Records-Limited/microvault/pkg/pilot"
	"github.com/Shamba-Records-Limited/microvault/pkg/pin"
	"github.com/Shamba-Records-Limited/microvault/pkg/repository"
	"github.com/Shamba-Records-Limited/microvault/pkg/secrets"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar"
	"github.com/Shamba-Records-Limited/microvault/pkg/stellar/sourcelock"
	"github.com/Shamba-Records-Limited/microvault/pkg/user"
	"github.com/Shamba-Records-Limited/microvault/pkg/validation"
	"github.com/Shamba-Records-Limited/microvault/platform/cache"
	"github.com/Shamba-Records-Limited/microvault/platform/database"
)

// @title Microvault API
// @version 1.0
// @description A headless SEP-56 tokenized vault engine for microlending built on the stellar network.
// @termsOfService http://swagger.io/terms/
// @contact.name API Support
// @contact.email smugane@shambarecords.com
// @license.name AGPL-3.0
// @license.url https://www.gnu.org/licenses/agpl-3.0.en.html
// @host localhost:8080
// @BasePath /
func main() {
	logger := logging.Setup()

	shutdownTracing, err := telemetry.Setup(context.Background())
	if err != nil {
		log.Fatalf("Failed to set up tracing: %v", err)
	}

	bootCtx, bootCancel := context.WithTimeout(context.Background(), 30*time.Second)
	boot, err := secrets.Boot(bootCtx, secrets.Request{
		secrets.Platform:       secrets.Required,
		secrets.Database:       secrets.Required,
		secrets.YellowCard:     secrets.Required,
		secrets.AfricasTalking: secrets.IfPresent,
		secrets.MobileSasa:     secrets.IfPresent,
		secrets.Mpesa:          secrets.IfPresent,
		secrets.Airtel:         secrets.IfPresent,
	})
	bootCancel()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}
	cfg := boot.Config
	if err := cfg.Auth.Validate(); err != nil {
		log.Fatalf("Auth configuration is invalid: %v", err)
	}
	if err := cfg.Payments.YellowCard.Validate(); err != nil {
		log.Fatalf("YellowCard configuration is invalid: %v", err)
	}

	// Core does not construct a Daraja client, but it does receive Daraja's
	// callbacks, so the slug and the egress allowlist have to be right here
	// too — an unvalidated core is where a forged confirmation would land.
	if err := cfg.Payments.Airtel.Validate(cfg.Server.ServerEnvironment); err != nil {
		log.Fatalf("Airtel configuration is invalid: %v", err)
	}

	if err := cfg.Payments.Mpesa.ValidateIfEnabled(cfg.Server.ServerEnvironment); err != nil {
		log.Fatalf("M-Pesa config invalid: %v", err)
	}

	if err := cfg.Mobile.Validate(); err != nil {
		log.Fatalf("Mobile config invalid: %v", err)
	}

	keyCtx, keyCancel := context.WithTimeout(context.Background(), 30*time.Second)
	kr, err := keyring.Load(keyCtx, cfg, keyring.Request{
		keyring.Treasury: keyring.Sign,
		keyring.Server:   keyring.Sign,
	}, keyring.WithClient(boot.OpenBao))
	keyCancel()
	if err != nil {
		log.Fatalf("Failed to load signing keys: %v", err)
	}

	// ---- Initialize Validation Service ----
	// Initialize validation service used universally across controllers
	validationService := validation.NewValidatorService()
	slog.Info("Validation service initialized")

	// ---- Initialize Platform Services ----
	// Load database
	_, err = database.GetConnection("core", &cfg.Postgres)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}

	slog.Info("Database connection successful")

	// Load cache
	redisClient, err := cache.GetConnection("core", &cfg.Redis)
	if err != nil {
		log.Fatalf("Failed to connect to redis: %v", err)
	}

	slog.Info("Redis connection successful")

	// ---- Initialize Authentication Services ----
	// Initialize challenge store with Redis
	challengeStore, err := auth.NewRedisStore(redisClient, "microvault:auth")
	if err != nil {
		log.Fatalf("Failed to initialize challenge store: %v", err)
	}

	// Initialize challenge service
	challengeService, err := auth.NewChallengeService(&cfg.Auth, &cfg.Stellar, challengeStore, kr.Get(keyring.Server))
	if err != nil {
		log.Fatalf("Failed to initialize challenge service: %v", err)
	}

	// Initialize JWT service
	jwtService := auth.NewJWTService(&cfg.Auth)

	// Initialize auth controller
	authController := controllers.NewAuthController(challengeService, jwtService, cfg.Stellar.AdminPublicKey, validationService)

	// ---- Initialize Stellar Related Services ----
	// Initialize stellar client
	stellarClient := cfg.Stellar.NewRpcClient()
	slog.Info("Stellar RPC Client initialized")

	// Close stellar client
	defer func() {
		slog.Info("Closing Stellar client")
		if err := stellarClient.Close(); err != nil {
			slog.Error("Error closing Stellar client", slog.Any("error", err))
		}
	}()

	// Initialize Stellar service with both classic and Soroban support
	stellarService := stellar.NewService(
		stellarClient,
		cfg.Stellar.NetworkPassphrase,
		kr.Get(keyring.Treasury),
		cfg.Stellar.ContractID,
		cfg.Stellar.USDCIssuer,
	)
	slog.Info("Stellar service initialized")

	// ---- Initialize Repositories ----
	db, err := database.GetConnection("core", &cfg.Postgres)
	if err != nil {
		log.Fatalf("Failed to get database connection for repositories: %v", err)
	}
	// Submissions from the treasury and admin accounts are serialised with
	// every other process sharing this database.
	if lockDB, err := db.DB(); err != nil {
		log.Fatalf("Failed to get the database handle: %v", err)
	} else {
		sourcelock.Use(sourcelock.NewPostgres(lockDB))
	}

	repos, err := repository.NewRepositories(db)
	if err != nil {
		log.Fatalf("Failed to initialize repositories: %v", err)
	}
	slog.Info("Repositories initialized successfully")

	// A derivation index handed out twice derives one keypair for two users,
	// and the second account already exists on-chain with its master key at
	// weight 0 — unusable and unrecoverable. The sequence guarantees this only
	// while it moves forward, so re-arm it at every boot from the highest index
	// the rows still record. AccountIndexBase covers what the rows cannot: a
	// database rebuilt from scratch while the on-chain accounts persisted.
	if cfg.Stellar.AccountIndexBase <= 0 && cfg.Server.ServerEnvironment != "development" {
		log.Fatalf("ACCOUNT_INDEX_BASE must be set outside development: " +
			"without it a rebuilt database re-derives keypairs whose Stellar accounts already exist")
	}
	nextIndex, err := repos.Account.EnsureAccountIndexIntegrity(context.Background(), cfg.Stellar.AccountIndexBase)
	if err != nil {
		log.Fatalf("Failed to floor account index sequence: %v", err)
	}
	slog.Info("account index sequence floored", slog.Int64("next_index", nextIndex))

	// ---- Initialize Core Services ----
	// User and Account services
	userService := user.NewService(repos.User)
	accountService := account.NewService(repos.Account, repos.User)
	slog.Info("User and Account services initialized")

	// ---- Initialize Mobile Providers ----
	// Initialize USSD providers
	sessionMgr := ussd.NewSessionManager(redisClient, cfg.Mobile.SessionTimeout)
	menuRegistry := ussd.NewMenuRegistry()
	preset := ussd.NewStandardLoanMenuPreset()
	preset.Initialize(menuRegistry)

	// Get database connection for USSD adapter
	db, err = database.GetConnection("core", &cfg.Postgres)
	if err != nil {
		log.Fatalf("Failed to get database connection for USSD adapter: %v", err)
	}

	// Create USSD User Service Adapter with Stellar service integration
	userServiceAdapter, err := ussdadapters.NewUserServiceAdapter(
		userService,
		accountService,
		stellarService,
		db,
		ussdadapters.WalletConfig{
			TreasuryPublicKey: kr.Address(keyring.Treasury),
			USDCIssuer:        cfg.Stellar.USDCIssuer,
			EnableMultiSig:    cfg.Stellar.EnableMultiSig,
			LowThreshold:      uint32(cfg.Stellar.MultiSigLowThreshold),
			MediumThreshold:   uint32(cfg.Stellar.MultiSigMediumThreshold),
			HighThreshold:     uint32(cfg.Stellar.MultiSigHighThreshold),
		},
		nil, // Logger — falls back to slog.Default()
		alerts.LogAlerter{Logger: logger},
	)
	if err != nil {
		log.Fatalf("Failed to initialize USSD user service adapter: %v", err)
	}
	slog.Info("USSD user service adapter initialized")

	// Initialize SMS providers
	smsService := sms.NewSMSService()
	smsService.RegisterProvider(config.SMSProviderAfricasTalking, smsAfrica.NewAfricasTalkingSMSAdapter(
		cfg.Mobile.AfricasTalking.Username,
		cfg.Mobile.AfricasTalking.APIKey,
		cfg.Mobile.AfricasTalking.BaseURL,
		cfg.Mobile.AfricasTalking.HTTPTimeout,
	))
	senderID := cfg.Mobile.AfricasTalking.ResolveSenderID()
	if cfg.Mobile.SMSProvider == config.SMSProviderMobileSasa {
		ms := cfg.Mobile.MobileSasa
		smsService.RegisterProvider(config.SMSProviderMobileSasa, smsMobileSasa.New(
			mobilesasa.NewClient(ms.BaseURL, ms.APIToken, ms.HTTPTimeout), ms.SenderID, ms.CallbackURL))
		senderID = ms.SenderID
	}

	// ---- Initialize Notification Service ----
	smsLog, err := sms.NewLog(db)
	if err != nil {
		log.Fatalf("Failed to initialize SMS log: %v", err)
	}
	var notifier mvnotifications.Notifier
	smsProvider, providerErr := smsService.GetProvider(cfg.Mobile.SMSProvider)
	if providerErr == nil {
		notifier = mvnotifications.NewSMSNotifier(smsProvider, senderID,
			mvnotifications.WithSendRecorder(smsLog, cfg.Mobile.SMSProvider))
		slog.Info("SMS provider selected", slog.String("provider", cfg.Mobile.SMSProvider))
	} else {
		notifier = &mvnotifications.NoOpNotifier{}
	}
	loanNotifier, err := mvnotifications.NewSMSLoanNotifier(notifier)
	if err != nil {
		log.Fatalf("Failed to initialize loan notifier: %v", err)
	}

	// Initialize account notifier for registration and PIN lifecycle SMS
	accountNotifier, err := mvnotifications.NewSMSAccountNotifier(notifier)
	if err != nil {
		log.Fatalf("Failed to initialize account notifier: %v", err)
	}
	slog.Info("Notification service initialized")

	// ---- Initialize PIN Service ----
	pinRepo := pin.NewSecurityQuestionRepository(db)
	pinService := pin.NewService(repos.User, pinRepo, accountNotifier, cfg.Auth.PINLockoutDuration)
	slog.Info("PIN service initialized")

	// Initialize USSD handler with real services
	// Note: loanService and disbursementService are nil - will be implemented later
	repayPaybill := ""
	if cfg.Payments.Mpesa.Enabled() && cfg.Payments.Mpesa.CollectionShortcode > 0 {
		repayPaybill = strconv.FormatUint(uint64(cfg.Payments.Mpesa.CollectionShortcode), 10)
	}
	var pilotGate pilot.Gate
	if cfg.Mobile.PilotAccessGate {
		store, err := pilot.NewStore(db)
		if err != nil {
			log.Fatalf("Failed to build pilot store: %v", err)
		}
		pilotGate = store
		slog.Info("pilot access gate on")
	}

	handler := ussd.NewUSSDHandler(ussd.HandlerDeps{
		SessionManager:  sessionMgr,
		MenuRegistry:    menuRegistry,
		UserService:     userServiceAdapter,
		PINService:      pinService,
		AccountNotifier: accountNotifier,
		LoanNotifier:    loanNotifier,
		RepayPaybill:    repayPaybill,
		DialString:      cfg.Mobile.USSDDialString,
		Alerts:          alerts.LogAlerter{Logger: logger},
		PilotGate:       pilotGate,
	})
	ussdService := ussd.NewUSSDService(handler)

	// Register USSD providers; the callback URL's {provider} segment picks one.
	ussdService.RegisterProvider("africastalking", ussdAfrica.NewAfricasTalkingUSSDAdapter(
		cfg.Mobile.AfricasTalking.Username,
		cfg.Mobile.AfricasTalking.APIKey,
	))
	ussdService.RegisterProvider(ussdMobileSasa.ProviderName, ussdMobileSasa.New())

	var mobileSasaVerifier *mobilesasa.Verifier
	var ussdOpts []controllers.USSDOption
	if secret := cfg.Mobile.MobileSasa.WebhookSecret; secret != "" {
		mobileSasaVerifier = mobilesasa.NewVerifier(secret)
		ussdOpts = append(ussdOpts, controllers.WithRequestVerifier(ussdMobileSasa.ProviderName, mobileSasaVerifier.Verify))
	} else if cfg.Mobile.SMSProvider == config.SMSProviderMobileSasa {
		slog.Warn("MOBILESASA_WEBHOOK_SECRET is unset; Mobile Sasa callbacks are checked by token only")
	}

	// Initialize USSD controller
	ussdController := controllers.NewUSSDController(ussdService, cfg.Mobile.USSDCallbackToken, ussdOpts...)

	// ---- Initialize Application ----
	// Create a new fiber app. The proxy header is read only from a trusted
	// hop: without the trusted-proxy check, any client reaching the port could
	// set X-Forwarded-For and choose the address the Daraja allowlist sees.
	app := fiber.New(fiber.Config{
		ProxyHeader:          fiber.HeaderXForwardedFor,
		TrustProxy:           true,
		TrustProxyConfig:     fiber.TrustProxyConfig{Proxies: cfg.Server.TrustedProxyCIDRs},
		DisableFlashMessages: true,
	})

	// Initialize health checker middleware
	healthCheck := health.NewChecker(stellarClient, "core", "core")

	// Initialize middleware & pass health checker middleware
	middleware.FiberMiddleware(app, healthCheck, logger, nil)

	// Define swagger routes
	app.Get("/swagger/*", swagger.New(swagger.Config{
		DeepLinking:  false,
		DocExpansion: "list",
		OAuth: &swagger.OAuthConfig{
			AppName:  "OAuth Provider",
			ClientId: "21bb4edc-05a7-4afc-86f1-2e151e4ba6e2",
		},
		OAuth2RedirectUrl: "http://localhost:8080/swagger/oauth2-redirect.html",
	}))

	// Serve redoc.html at the root route
	app.Get("/", func(c fiber.Ctx) error {
		return c.SendFile("./cmd/microvault/docs/redoc-static.html")
	})
	app.Get("/login", func(c fiber.Ctx) error {
		return c.Redirect().Status(fiber.StatusSeeOther).To(cfg.Server.PortalBaseURL + "/login")
	})

	// Initialize webhook controller (event handler will be wired when disbursement service is ready)
	webhookController := controllers.NewWebhookController(nil, cfg.Payments.YellowCard.PublicKey, cfg.Payments.YellowCard.SecretKey)

	// Initialize SMS delivery report callback controller
	smsCallbackHandler := sms.NewDeliveryReportHandler(sms.WithLog(smsLog))
	smsCallbackController := controllers.NewSMSCallbackController(smsCallbackHandler, cfg.Mobile.SMSCallbackToken,
		controllers.WithReportParser(smsMobileSasa.ProviderName, smsMobileSasa.ReportParser(mobileSasaVerifier)))

	// Daraja callbacks are registered only when the integration is configured.
	// Unauthenticated by design — Daraja signs nothing; the unguessable slug
	// and the source-IP allowlist are the controls, and a production deploy
	// without an allowlist fails closed inside the controller.
	var darajaController *controllers.DarajaCallbackController
	if cfg.Payments.Mpesa.Enabled() && cfg.Payments.Mpesa.CallbackSlug != "" {
		resolveLoan := func(ctx context.Context, reference string) (string, error) {
			return repos.Mpesa.GetLoanIDByReference(ctx, reference)
		}
		darajaController = controllers.NewDarajaCallbackController(
			repos.Mpesa, cfg.Payments.Mpesa, cfg.Server.ServerEnvironment, resolveLoan)
		darajaController.EnableBalanceTracking(
			repos.MpesaBalance,
			int64(cfg.Payments.Mpesa.CollectionBalanceFloorKES),
			int64(cfg.Payments.Mpesa.DisbursementBalanceFloorKES),
			nil,
		)
	}

	// Hakikisha is registered only once its OAuth credentials are configured
	// — the paperwork (a signed reciprocal agreement) precedes the code path
	// being reachable at all.
	var hakikishaController *controllers.DarajaHakikishaController
	if cfg.Payments.Mpesa.Enabled() && cfg.Payments.Mpesa.HakikishaUsername != "" && cfg.Payments.Mpesa.HakikishaPassword != "" && cfg.Payments.Mpesa.HakikishaSigningKey != "" {
		hakikishaController = controllers.NewDarajaHakikishaController(
			repos.Mpesa, cfg.Payments.Mpesa, cfg.Server.ServerEnvironment)
	}

	// Airtel callbacks are registered on the same terms as Daraja's: only
	// when the rail is configured, and unauthenticated at the router — the
	// controller does its own hash verification and CIDR check.
	var airtelController *controllers.AirtelCallbackController
	if cfg.Payments.Airtel.CallbackSlug != "" {
		airtelController = controllers.NewAirtelCallbackController(
			repos.Airtel, cfg.Payments.Airtel, cfg.Server.ServerEnvironment)
	}

	routes.PublicRoutes(app, authController, ussdController, webhookController, smsCallbackController, darajaController, hakikishaController, airtelController) // Register public routes

	// Create a channel to listen for OS signals
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Run the server in a separate goroutine
	go func() {
		slog.Info("starting core server", slog.String("core_addr", cfg.Server.CoreAddr()))
		if err := app.Listen(cfg.Server.CoreAddr(), fiber.ListenConfig{DisableStartupMessage: true}); err != nil {
			slog.Error("Server Listen error", slog.Any("error", err))
		}
	}()

	// Block main goroutine until a signal is received
	sig := <-sigChan
	slog.Info("received signal, shutting down", slog.String("signal", sig.String()))

	// Tell Fiber to shut down
	if err := app.Shutdown(); err != nil {
		slog.Error("Fiber shutdown error", slog.Any("error", err))
	}
	slog.Info("Fiber server shut down")

	// Close database connections
	if err := database.CloseAll(); err != nil {
		slog.Error("Database shutdown error", slog.Any("error", err))
	} else {
		slog.Info("Database connections closed successfully")
	}

	// Close cache connections
	if err := cache.CloseAll(); err != nil {
		slog.Error("Cache shutdown error", slog.Any("error", err))
	} else {
		slog.Info("Cache connections closed successfully")
	}

	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFlush()
	if err := shutdownTracing(flushCtx); err != nil {
		slog.Error("tracing shutdown error", slog.Any("error", err))
	}

	slog.Info("Core application shutdown complete")
}
