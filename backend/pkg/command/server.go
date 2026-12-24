package command

import (
	"context"
	"crypto/tls"
	"fmt"
	stdhttp "net/http"
	"os/signal"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/opencloud-eu/opencloud/pkg/account"
	"github.com/opencloud-eu/opencloud/pkg/config/configlog"
	"github.com/opencloud-eu/opencloud/pkg/cors"
	"github.com/opencloud-eu/opencloud/pkg/log"
	"github.com/opencloud-eu/opencloud/pkg/middleware"
	"github.com/opencloud-eu/opencloud/pkg/runner"
	"github.com/opencloud-eu/opencloud/pkg/version"
	"github.com/opencloud-eu/opencloud/reva/pkg/rgrpc/todo/pool"

	"github.com/metadist/synaplan-opencloud/internal/cs3permission"
	"github.com/metadist/synaplan-opencloud/internal/cs3reader"
	"github.com/metadist/synaplan-opencloud/internal/delegation"
	"github.com/metadist/synaplan-opencloud/internal/handler"
	"github.com/metadist/synaplan-opencloud/internal/idp"
	"github.com/metadist/synaplan-opencloud/internal/natskv"
	"github.com/metadist/synaplan-opencloud/internal/preferences"
	"github.com/metadist/synaplan-opencloud/internal/settings"
	"github.com/metadist/synaplan-opencloud/internal/synaplanapi"
	"github.com/metadist/synaplan-opencloud/internal/synaplanauth"
	"github.com/metadist/synaplan-opencloud/internal/synced"
	"github.com/metadist/synaplan-opencloud/internal/tokenexchange"
	"github.com/metadist/synaplan-opencloud/pkg/config"
	"github.com/metadist/synaplan-opencloud/pkg/config/parser"
	"github.com/spf13/cobra"
)

// Server is the entrypoint for the server command.
func Server(cfg *config.Config) *cobra.Command {
	return &cobra.Command{
		Use:   "server",
		Short: fmt.Sprintf("start the %s service without runtime (unsupervised mode)", cfg.Service.Name),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			return configlog.ReturnError(parser.ParseConfig(cfg))
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			logger := log.Configure(cfg.Service.Name, cfg.Commons, cfg.LogLevel)

			var cancel context.CancelFunc
			if cfg.Context == nil {
				cfg.Context, cancel = signal.NotifyContext(context.Background(), runner.StopSignals...)
				defer cancel()
			}
			ctx := cfg.Context

			tm, err := pool.StringToTLSMode(cfg.GRPCClientTLS.Mode)
			if err != nil {
				return err
			}
			gws, err := pool.GatewaySelector(
				cfg.RevaGateway,
				pool.WithTLSMode(tm),
				pool.WithTLSCACert(cfg.GRPCClientTLS.CACert),
			)
			if err != nil {
				return fmt.Errorf("could not get reva client selector: %s", err)
			}

			cs3 := cs3reader.New(gws, cfg.Insecure)
			cs3.SetMachineAuth(cfg.MachineAuthAPIKey)

			var editor synaplanapi.RequestEditorFn
			var delegated *handler.Delegated
			if cfg.SynaplanAPIKey != "" {
				logger.Warn().Msg("synaplan-opencloud: using shared API key auth — all calls will appear to Synaplan as a single user")
				editor = synaplanauth.NewAPIKeyRequestEditor(cfg.SynaplanAPIKey)
			} else {
				provider := idp.New(cfg.OIDCIssuer, idp.Endpoints{
					Authorization: cfg.OIDCAuthorizationEndpoint,
					Token:         cfg.OIDCTokenEndpoint,
					Revocation:    cfg.OIDCRevocationEndpoint,
				}, identityProviderClient(cfg.Insecure))
				exchanger := tokenexchange.New(
					provider.TokenEndpoint,
					cfg.OIDCExchangeClientID,
					cfg.OIDCExchangeSecret,
					cfg.OIDCTargetAudience,
					&stdhttp.Client{Timeout: 10 * time.Second, Transport: outboundTransport(cfg.Insecure)},
				)
				editor = synaplanauth.NewRequestEditor(exchanger)
				inner, err := delegationStore(cfg, logger)
				if err != nil {
					return err
				}
				defer func() { _ = inner.Close() }()
				secret := cfg.Store.EncryptionSecret
				if secret == "" {
					logger.Warn().Msg("synaplan-opencloud: SYNAPLAN_STORE_ENCRYPTION_SECRET is not set; the offline tokens are encrypted with a key derived from the exchange client secret")
					secret = cfg.OIDCExchangeSecret
				}
				keys, err := delegation.NewLocalKeys(append([]string{secret}, cfg.Store.EncryptionPreviousSecrets...)...)
				if err != nil {
					return fmt.Errorf("could not set up the delegation store key: %w", err)
				}
				store := delegation.NewSealedStore(inner, keys)
				prefs, err := preferencesStore(cfg)
				if err != nil {
					return err
				}
				defer func() { _ = prefs.Close() }()
				kept, err := syncedStore(cfg, inner)
				if err != nil {
					return err
				}
				delegated = &handler.Delegated{
					Tokens: delegation.New(delegation.Config{
						Provider:     provider,
						ClientID:     cfg.OIDCExchangeClientID,
						ClientSecret: cfg.OIDCExchangeSecret,
						HTTPClient:   identityProviderClient(cfg.Insecure),
						Store:        store,
						StoreFailed: func(err error) {
							logger.Warn().Err(err).Msg("synaplan-opencloud: could not use the token store")
						},
					}),
					Exchanger:     exchanger,
					Audience:      cfg.OIDCTargetAudience,
					Preferences:   prefs,
					UserClaim:     cfg.UserOIDCClaim,
					UserAttribute: cfg.UserCS3Claim,
					Synced:        kept,
				}
			}

			settingsStore, err := adminSettingsStore(cfg, logger)
			if err != nil {
				return err
			}
			defer func() { _ = settingsStore.Close() }()

			h, err := handler.New(editor, cfg.SynaplanURL, cs3, delegated, handler.Admin{
				Permissions: cs3permission.New(gws),
				Settings:    settingsStore,
				Defaults: settings.Values{
					DefaultAnswerLanguage: cfg.DefaultAnswerLanguage,
					UseUserLanguage:       cfg.UseUserLanguage,
				},
			})
			if err != nil {
				return fmt.Errorf("could not create handler: %w", err)
			}
			if err := h.SetUpstream(&stdhttp.Client{Transport: outboundTransport(cfg.Insecure)}); err != nil {
				return err
			}
			h.SetMaxCopyBytes(cfg.MaxCopyBytes)
			if cfg.SynaplanAPIKey != "" {
				h.UseSharedKey()
			}
			if delegated != nil && cfg.MachineAuthAPIKey == "" {
				logger.Info().Msg("synaplan-opencloud: OC_MACHINE_AUTH_API_KEY is not set; watched files are only sent when a person checks a watch themselves, and files are not kept up to date")
			}
			go h.RunReconciler(ctx)

			accountUUID, err := middleware.ExtractAccountUUID(
				account.Logger(logger),
				account.JWTSecret(cfg.TokenManager.JWTSecret),
			)
			if err != nil {
				return err
			}

			mux := chi.NewMux()
			mux.Use(
				chimiddleware.RequestID,
				middleware.Version(
					cfg.Service.Name,
					version.GetString(),
				),
				middleware.Logger(logger),
				accountUUID,
				middleware.Cors(
					cors.Logger(logger),
					cors.AllowedOrigins(cfg.HTTP.CORS.AllowedOrigins),
					cors.AllowedMethods(cfg.HTTP.CORS.AllowedMethods),
					cors.AllowedHeaders(cfg.HTTP.CORS.AllowedHeaders),
					cors.AllowCredentials(cfg.HTTP.CORS.AllowCredentials),
				),
			)

			// Public — <img> can't send a Bearer header.
			mux.Get("/api/synaplan/assets/brand-icon", h.BrandIcon)
			mux.Get("/api/synaplan/assets/{name}", h.Asset)
			// Public: Synaplan calls it, and a notification is a signed token.
			mux.Post("/api/synaplan/inbound", h.Inbound)

			mux.Group(func(r chi.Router) {
				r.Use(synaplanauth.Middleware)
				r.Get("/api/synaplan/me", h.Me)
				r.Get("/api/synaplan/instance", h.InstanceStatus)
				r.Get("/api/synaplan/settings", h.Settings)
				r.Put("/api/synaplan/settings", h.SaveSettings)
				r.Post("/api/synaplan/translate", h.Translate)
				r.Post("/api/synaplan/summarize", h.Summarize)
				r.Post("/api/synaplan/chat", h.Chat)
				r.Get("/api/synaplan/models", h.Models)
				r.Post("/api/synaplan/knowledge", h.AddToKnowledge)
				r.Get("/api/synaplan/knowledge/groups", h.KnowledgeGroups)
				r.Get("/api/synaplan/knowledge/status", h.KnowledgeStatus)
				r.Post("/api/synaplan/knowledge/sync", h.KnowledgeSyncNow)
				r.Post("/api/synaplan/cloud/status", h.CloudStatus)
				r.Get("/api/synaplan/from-synaplan", h.ListSynaplanFiles)
				r.Post("/api/synaplan/from-synaplan", h.CopyFromSynaplan)
				r.Delete("/api/synaplan/knowledge", h.RemoveFromKnowledge)
				r.Post("/api/synaplan/files", h.SaveToSpace)
				r.Post("/api/synaplan/media", h.GenerateImage)
				r.Post("/api/synaplan/media/save", h.SaveImage)
				r.Get("/api/synaplan/delegation", h.DelegationStatus)
				r.Post("/api/synaplan/delegation", h.DelegationConnect)
				r.Delete("/api/synaplan/delegation", h.DelegationDisconnect)
				r.Get("/api/synaplan/connection", h.Connection)
				r.Get("/api/synaplan/preferences", h.Preferences)
				r.Put("/api/synaplan/preferences", h.SavePreferences)
				r.Get("/api/synaplan/watches/options", h.WatchOptions)
				r.Post("/api/synaplan/watches", h.WatchStart)
				r.Delete("/api/synaplan/watches", h.WatchStop)
				r.Post("/api/synaplan/watches/reconcile", h.WatchReconcileNow)
				r.Get("/api/synaplan/read-scope", h.ReadScope)
				r.Put("/api/synaplan/read-scope", h.SetReadScope)
			})

			server := &stdhttp.Server{
				Addr:    cfg.HTTP.Addr,
				Handler: mux,
			}

			gr := runner.NewGroup()
			gr.Add(runner.NewGolangHttpServerRunner(cfg.Service.Name+".http", server))

			logger.Info().
				Str("addr", cfg.HTTP.Addr).
				Str("synaplan_url", cfg.SynaplanURL).
				Msg("synaplan-opencloud backend listening")

			grResults := gr.Run(ctx)

			for _, grResult := range grResults {
				if grResult.RunnerError != nil {
					return grResult.RunnerError
				}
			}
			return nil
		},
	}
}

// outboundTransport is the TLS transport for this service's own HTTPS
// calls. insecure skips certificate verification, the same OC_INSECURE
// switch the CS3 gateway uses. A private CA stays verified when it is
// in SSL_CERT_FILE; leave insecure unset then.
func outboundTransport(insecure bool) *stdhttp.Transport {
	transport := stdhttp.DefaultTransport.(*stdhttp.Transport).Clone()
	if insecure {
		// OC_INSECURE is the development switch. Verification stays on
		// unless it is set, so a private CA in SSL_CERT_FILE is checked.
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // OC_INSECURE, development only
	}
	return transport
}

// identityProviderClient talks to the identity provider. insecure accepts
// a self-signed certificate, as OC_INSECURE does for the rest of the
// outbound HTTPS calls (development only).
func identityProviderClient(insecure bool) *stdhttp.Client {
	return &stdhttp.Client{Timeout: 15 * time.Second, Transport: outboundTransport(insecure)}
}

// syncedStore keeps the files people keep up to date where the offline
// tokens are: a bucket of its own on the same NATS connection, or this
// process's memory.
func syncedStore(cfg *config.Config, tokens delegation.Store) (synced.Store, error) {
	nats, ok := tokens.(*delegation.NATSStore)
	if !ok {
		return synced.NewMemoryStore(), nil
	}
	store, err := synced.NewNATS(nats.JetStream(), cfg.Store.SyncedDatabase, cfg.Store.Replicas)
	if err != nil {
		return nil, fmt.Errorf("could not open the store of kept files: %w", err)
	}
	return store, nil
}

// delegationStore is the store the configuration names. There is no
// fallback: a store that is not supported stops the service.
func delegationStore(cfg *config.Config, logger log.Logger) (delegation.Store, error) {
	switch cfg.Store.Store {
	case "memory":
		logger.Warn().Msg("synaplan-opencloud: offline tokens are kept in memory; a restart forgets them and other replicas never see them")
		return delegation.NewMemoryStore(), nil
	case "nats-js-kv":
		nats := natsConfig(cfg)
		store, err := delegation.NewNATS(delegation.NATSConfig{
			Nodes:     nats.Nodes,
			Bucket:    cfg.Store.Database,
			Replicas:  cfg.Store.Replicas,
			Username:  nats.Username,
			Password:  nats.Password,
			EnableTLS: nats.EnableTLS,
			Insecure:  nats.Insecure,
			RootCAs:   nats.RootCAs,
		})
		if err != nil {
			return nil, fmt.Errorf("could not open the delegation store: %w", err)
		}
		return store, nil
	default:
		return nil, fmt.Errorf("synaplan-opencloud: store %q is not supported; set SYNAPLAN_STORE to nats-js-kv or memory (it may be inherited from OC_PERSISTENT_STORE)", cfg.Store.Store)
	}
}

// preferencesStore keeps each person's own settings in the same store as
// the offline tokens, in a bucket of its own. delegationStore already
// refused a store that is not supported. The two buckets must differ: both
// key a person by the same encoded subject, so a shared bucket would let a
// saved setting overwrite that person's offline token.
func preferencesStore(cfg *config.Config) (preferences.Store, error) {
	if cfg.Store.Store == "memory" {
		return preferences.NewMemoryStore(), nil
	}
	if cfg.Store.PreferencesDatabase == cfg.Store.Database {
		return nil, fmt.Errorf("synaplan-opencloud: SYNAPLAN_STORE_PREFERENCES_DATABASE and SYNAPLAN_STORE_DATABASE both name the bucket %q; give each its own", cfg.Store.Database)
	}
	store, err := preferences.NewNATS(natsConfig(cfg), cfg.Store.PreferencesDatabase, cfg.Store.Replicas)
	if err != nil {
		return nil, fmt.Errorf("could not open the preferences store: %w", err)
	}
	return store, nil
}

// adminSettingsStore keeps the administrator's settings in the store the
// configuration names, in both auth modes. Like the token store it has no
// fallback.
func adminSettingsStore(cfg *config.Config, logger log.Logger) (settings.Store, error) {
	switch cfg.Store.Store {
	case "memory":
		logger.Warn().Msg("synaplan-opencloud: the administrator's settings are kept in memory; a restart forgets them and other replicas never see them")
		return settings.NewMemoryStore(), nil
	case "nats-js-kv":
		store, err := settings.NewNATS(natsConfig(cfg), cfg.Store.SettingsDatabase, cfg.Store.Replicas)
		if err != nil {
			return nil, fmt.Errorf("could not open the settings store: %w", err)
		}
		return store, nil
	default:
		return nil, fmt.Errorf("synaplan-opencloud: store %q is not supported; set SYNAPLAN_STORE to nats-js-kv or memory (it may be inherited from OC_PERSISTENT_STORE)", cfg.Store.Store)
	}
}

// natsConfig is how both stores reach OpenCloud's NATS.
func natsConfig(cfg *config.Config) natskv.Config {
	return natskv.Config{
		Nodes:     cfg.Store.Nodes,
		Username:  cfg.Store.AuthUsername,
		Password:  cfg.Store.AuthPassword,
		EnableTLS: cfg.Store.EnableTLS,
		Insecure:  cfg.Store.TLSInsecure,
		RootCAs:   cfg.Store.TLSRootCACertificate,
	}
}
