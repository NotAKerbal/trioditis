// Package host assembles a bridge host process: one network connector under bridgev2,
// Trioditis's MatrixConnector, the journal and its pusher, and the command server.
package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	_ "go.mau.fi/util/dbutil/litestream" // registers the sqlite3-fk-wal driver

	_ "github.com/lib/pq"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/networkid"

	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/connector"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/effect"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/gateway"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ids"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/keys"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/ledger"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/media"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/seal"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/server"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/signin"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/store"
	"github.com/NotAKerbal/trioditis/apps/bridge-host/internal/trustclient"
)

// Config configures one bridge host process.
type Config struct {
	Network string
	HostID  string
	DataDir string
	// RestoreID names the last restore of this server (deploy/trioditis restore, RESTORE_ID in
	// deploy/.env), if there was one: a database that hasn't settled that one yet holds the
	// backup's queue, which is settled at start rather than run.
	RestoreID string
	// DatabaseType is "sqlite3-fk-wal" (default) or "postgres"; DatabaseURI defaults to a
	// SQLite file in DataDir.
	DatabaseType string
	DatabaseURI  string

	ListenAddr  string
	CommandAddr string

	GatewayURL    string
	InternalToken string
	BridgeKey     seal.KeyPair

	NetworkConnector bridgev2.NetworkConnector
	// KeyFetcher replaces the gateway as the source of recipient keys, for dev and tests.
	KeyFetcher keys.Fetcher
	// TrustURL is core mode's trust service (its host listener, ADR 0016 of the v2 repository,
	// phase 3 slice 3a): when set, it is the only source of recipient keys (the bound identity
	// key, read fresh, never cached), and every command is checked against the person's
	// binding when admitted and just before it runs.
	TrustURL string
	// TrustFiles is core mode's trust files folder (trust.json, as the v2 install's prepare
	// writes it): the verifier reads Core's bridge JWKS, the issuer and the epochs there (3b).
	TrustFiles string
	// HoldCommands, if set, holds stored commands while it says so (the fixture's test seam).
	HoldCommands func() bool
	// Gated says every submission point of the network's connector passes the effect gate
	// (networks.Network.Gated).
	Gated bool
	// Hooks are the fork hooks the host checks at start (effect.Hooks() if nil); a test gives
	// one that was left out of effect.Install.
	Hooks []effect.Hook
	// FencePoll is how often the host reads the trust service's fence (core mode); a second if
	// zero.
	FencePoll time.Duration
	// AdjustBridgeConfig lets callers change bridgev2's settings: tests, and a network's own
	// backfill pacing.
	AdjustBridgeConfig func(*bridgeconfig.BridgeConfig)
	SendTimeout        time.Duration
	// Signin, if set, runs cookie login steps in the sign-in browser.
	Signin *signin.Launcher

	Log zerolog.Logger
}

// Host is a running bridge host.
type Host struct {
	Config    Config
	DB        *dbutil.Database
	Store     *store.Store
	Keys      *keys.Keys
	Bridge    *bridgev2.Bridge
	Connector *connector.Connector
	Pusher    *gateway.Pusher

	listener   net.Listener
	httpServer *http.Server
	cancel     context.CancelFunc
	done       chan struct{}
	workerDone chan struct{}
	// postStart closes once bridgev2's post-start work is done; stopPostStart cuts it short.
	postStart     chan struct{}
	stopPostStart context.CancelFunc
	trust         *trustclient.Client
	fenceDone     chan struct{}
	stopReconcile context.CancelFunc
	ledgerCfg     *ledger.Config
	reconcileDone chan struct{}
	stopping      atomic.Bool
}

// Stalls is a network connector's stall switches at named points (the fixture's test seam): the
// ledger's install steps are held there too.
type Stalls interface {
	StallAt(ctx context.Context, point string)
}

// configureLedger sets the process's ledger for this host: enabled where the gate decides (core
// mode on a gated network).
func (h *Host) configureLedger() {
	keyPair := h.Config.BridgeKey
	cfg := ledger.Config{Enabled: h.trust != nil && h.Config.Gated, Network: h.Config.Network, Store: h.Store,
		BridgeKey: h.Config.BridgeKey.Public, BridgeKeyPair: &keyPair, Log: h.Config.Log.With().Str("component", "ledger").Logger()}
	if h.trust != nil {
		cfg.Trust = h.trust
	}
	if st, ok := h.Config.NetworkConnector.(Stalls); ok {
		cfg.Stall = st.StallAt
	}
	h.ledgerCfg = ledger.Process().Configure(cfg)
}

// reconcile runs the ledger's reconciler at start, then every ledger.RetryEvery in the
// background until the host stops: a run that couldn't finish, or a settling that ran out of its
// quick retries (a disconnect's, an install's abort), is finished without a restart. Until then a
// disagreeing account acts for no one: the gate checks both stores at every effect.
func (h *Host) reconcile(ctx context.Context) {
	if h.trust == nil || !h.Config.Gated {
		return
	}
	if _, err := ledger.Process().Reconcile(ctx, h.Bridge, h.Connector.LoginLive); err != nil {
		h.Config.Log.Warn().Msg("The ledger's reconciler couldn't finish; it runs again in the background")
	}
	// The operator's cleanup orders (3c-2b) are taken on the same beat.
	ledger.Process().RunOrders(ctx, h.Connector.Remover(), h.trust, h.trust)
	runCtx, cancel := context.WithCancel(h.Bridge.BackgroundCtx)
	h.stopReconcile, h.reconcileDone = cancel, make(chan struct{})
	go func() {
		defer close(h.reconcileDone)
		ticker := time.NewTicker(ledger.RetryEvery)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			}
			if !ledger.Process().Current(h.ledgerCfg) {
				return // a later host in this process has the ledger
			}
			if _, err := ledger.Process().Reconcile(runCtx, h.Bridge, h.Connector.LoginLive); err != nil && runCtx.Err() == nil {
				h.Config.Log.Warn().Msg("A ledger reconciler run couldn't finish; it runs again")
			}
			ledger.Process().RunOrders(runCtx, h.Connector.Remover(), h.trust, h.trust)
		}
	}()
}

// BridgeConfig is bridgev2's configuration for Trioditis. See docs/PLAN.md, Bridge host.
func BridgeConfig() *bridgeconfig.BridgeConfig {
	everyone := &bridgeconfig.Permissions{SendEvents: true, Login: true, DoublePuppet: true, MaxLogins: 10}
	return &bridgeconfig.BridgeConfig{
		// Nobody sends bridge bot commands in Trioditis. A prefix nobody can type keeps a
		// message that starts with "!wa" from being swallowed as one.
		CommandPrefix: "\x00trioditis-commands-disabled",
		// Each person gets their own copy of a shared chat. Irreversible once portals exist.
		SplitPortals:          true,
		PrivateChatPortalMeta: true,
		// A chat's events are handled synchronously, in the goroutine that queues them. A send
		// is then handed to the connector the moment the bridge host lets it go, right after
		// its deadline is checked, and a chat stuck inside a connector holds only that chat's
		// lane. It also makes mautrix-whatsapp keep whatsmeow's decrypted-event buffer, so a
		// message whose handling a crash cuts off is bridged when WhatsApp redelivers it (see
		// the README, Plaintext at rest).
		PortalEventBuffer: 0,
		// How long a send waits for a login that is reconnecting before it fails. Bounded, so
		// a send checked against its deadline can't wait long after the check.
		SendReconnectWait: connector.SendReconnectWait,
		// A repeated Matrix-side event with the same ID is recognized instead of resent.
		DeduplicateMatrixMessages: true,
		BridgeNotices:             false,
		Permissions:               bridgeconfig.PermissionConfig{ids.ServerName: everyone},
		Backfill: bridgeconfig.BackfillConfig{
			Enabled:              true,
			MaxInitialMessages:   50,
			MaxCatchupMessages:   500,
			UnreadHoursThreshold: 720,
			Queue: bridgeconfig.BackfillQueueConfig{
				Enabled:    true,
				BatchSize:  100,
				BatchDelay: 20,
				MaxBatches: -1,
			},
		},
	}
}

// New builds a host without starting it.
func New(cfg Config) (*Host, error) {
	if cfg.NetworkConnector == nil {
		return nil, errors.New("host: a network connector is required")
	}
	if cfg.HostID == "" {
		cfg.HostID = cfg.Network + "-1"
	}
	if len(cfg.HostID) > 64 {
		return nil, errors.New("host: the host ID is at most 64 characters")
	}
	if cfg.DatabaseType == "" {
		cfg.DatabaseType = "sqlite3-fk-wal"
	}
	if cfg.DatabaseURI == "" {
		cfg.DatabaseURI = "file:" + filepath.Join(cfg.DataDir, cfg.Network+".db") + "?_txlock=immediate"
	}
	db, err := dbutil.NewFromConfig("trioditis-bridge-host-"+cfg.Network, dbutil.Config{PoolConfig: dbutil.PoolConfig{
		Type: cfg.DatabaseType, URI: cfg.DatabaseURI, MaxOpenConns: 5, MaxIdleConns: 1,
	}}, dbutil.ZeroLogger(cfg.Log.With().Str("db_section", "main").Logger()))
	if err != nil {
		return nil, fmt.Errorf("host: failed to open database: %w", err)
	}
	h := &Host{Config: cfg, DB: db}
	h.Store = store.New(db, dbutil.ZeroLogger(cfg.Log.With().Str("db_section", "trioditis").Logger()))
	fetcher := cfg.KeyFetcher
	var client *gateway.Client
	if cfg.GatewayURL != "" {
		client = gateway.NewClient(cfg.GatewayURL, cfg.InternalToken)
		if fetcher == nil {
			fetcher = client
		}
	}
	var trust *trustclient.Client
	if cfg.TrustURL != "" {
		if cfg.TrustFiles == "" {
			return nil, errors.New("host: core mode needs the trust files' folder")
		}
		if trust, err = trustclient.New(cfg.TrustURL); err != nil {
			return nil, err
		}
		fetcher = trust
	}
	if fetcher == nil {
		return nil, errors.New("host: a gateway URL or key fetcher is required")
	}
	h.Keys = keys.New(fetcher, h.Store)
	h.Keys.Bound = trust != nil
	mediaStore, err := media.New(filepath.Join(cfg.DataDir, "media", cfg.Network))
	if err != nil {
		return nil, err
	}
	if client != nil {
		h.Pusher = gateway.NewPusher(client, h.Store, cfg.HostID, cfg.Network, cfg.CommandAddr, cfg.Log.With().Str("component", "pusher").Logger())
	}
	notify := func() {}
	var history connector.HistoryGate
	if h.Pusher != nil {
		notify = h.Pusher.Wake
		history = h.Pusher
	}
	h.Connector = connector.New(connector.Options{
		Network: cfg.Network, Store: h.Store, Keys: h.Keys, Media: mediaStore,
		BridgeKey: cfg.BridgeKey,
		Notify:    notify, SendTimeout: cfg.SendTimeout, Signin: cfg.Signin,
		History: history, Hold: cfg.HoldCommands, Gated: cfg.Gated,
	})
	if trust != nil {
		h.Connector.Trust = trust
		h.Connector.TrustFiles = cfg.TrustFiles
		h.trust = trust
	}
	// The effect gate (3c): every fork's hook set before any network client is made; and the
	// provider-state ledger's install hook (3c-2).
	effect.Install()
	ledger.Install()
	bridgeCfg := BridgeConfig()
	if cfg.AdjustBridgeConfig != nil {
		cfg.AdjustBridgeConfig(bridgeCfg)
	}
	h.Bridge = bridgev2.NewBridge(networkid.BridgeID(cfg.Network), db, cfg.Log, bridgeCfg, h.Connector, cfg.NetworkConnector,
		// bridgev2's own command processor: the WhatsApp connector registers commands on it
		// and asserts its type. The unreachable prefix above means it never runs.
		func(br *bridgev2.Bridge) bridgev2.CommandProcessor { return commands.NewProcessor(br) })
	return h, nil
}

// Start upgrades the database, starts the network connector and logins, and begins
// serving commands and pushing events.
func (h *Host) Start(ctx context.Context) error {
	// The effect gate (ADR 0016 of the v2 repository, phase 3 slice 3c): every hook installed,
	// or nothing starts; then this host's policy, before any connector loads.
	hooks := h.Config.Hooks
	if hooks == nil {
		hooks = effect.Hooks()
	}
	if err := effect.VerifyHooks(hooks); err != nil {
		return fmt.Errorf("host: %w", err)
	}
	if !bridgev2.LoginLedgerInstalled() {
		return errors.New("host: bridgev2 has no login ledger installed")
	}
	gate := effect.Process()
	gate.Fence.Reset()
	gate.Configure(h.Connector.GateConfig())
	h.configureLedger()
	if err := h.Store.Upgrade(ctx); err != nil {
		return fmt.Errorf("host: failed to upgrade Trioditis tables: %w", err)
	}
	// Opaque IDs are hashed with a key kept in the database, so they survive a new bridge
	// key. A database from before the key existed keeps the IDs it has.
	idKey, err := h.Store.IDKey(ctx, ids.LegacyOpaqueKey(h.Config.BridgeKey.Private[:]))
	if err != nil {
		return fmt.Errorf("host: failed to load the ID key: %w", err)
	}
	h.Connector.Opaque = ids.NewOpaquer(idKey)
	if err = h.Connector.MarkInFlightUnknown(ctx); err != nil {
		return fmt.Errorf("host: failed to settle interrupted sends: %w", err)
	}
	// A crash between an acknowledgement and its scrub, in an older version, could leave a
	// login code behind; whatever the gateway has is scrubbed at every start.
	if acked, err := h.Store.AckedThrough(ctx); err != nil {
		return fmt.Errorf("host: failed to read the journal state: %w", err)
	} else if err = h.Store.ScrubLoginDisplays(ctx, acked); err != nil {
		return fmt.Errorf("host: failed to scrub login codes: %w", err)
	}
	// bridgev2.Start, with its post-start work tracked so Stop can wait for it.
	bridgeCtx := h.Bridge.Log.WithContext(ctx)
	if err = h.Bridge.StartConnectors(bridgeCtx); err == nil {
		// The provider-state ledger's reconciler (3c-2), once the connector has started and before
		// any login connects: the host's database and the trust store left agreeing.
		h.reconcile(bridgeCtx)
		err = h.Bridge.StartLogins(bridgeCtx)
	}
	if err != nil {
		return fmt.Errorf("host: failed to start bridge: %w", err)
	}
	postCtx, stopPostStart := context.WithCancel(bridgeCtx)
	h.postStart, h.stopPostStart = make(chan struct{}), stopPostStart
	go func() {
		defer close(h.postStart)
		h.Bridge.PostStart(postCtx)
		// Here, so a stop waits for it as for bridgev2's own post-start work.
		if err := h.Connector.RefreshCollages(postCtx); err != nil && postCtx.Err() == nil {
			h.Bridge.Log.Warn().Err(err).Msg("Choosing chats' collages failed; they're chosen again at the next start")
		}
		if err := h.Connector.DescribeDirectChats(postCtx); err != nil && postCtx.Err() == nil {
			h.Config.Log.Warn().Str("error_type", fmt.Sprintf("%T", err)).Msg("Describing direct chats again failed; it is tried again at the next start")
		}
		// Last, and until the host stops: it fetches again the pictures of contacts who were
		// sent without one.
		h.Connector.RunAvatarRepairs(postCtx)
	}()
	// Restored from a backup since this database last started: the queue in it is the backup's,
	// so nothing it holds runs (SettleRestored). Every restore names itself (RestoreID, from
	// deploy/.env), and the database keeps the last one it settled, so the decision follows
	// the queue itself, whichever volumes the backup had. The ID is recorded only once every
	// such command is settled and its status is in the journal, which the pusher delivers; a
	// start that stops before then settles again on the next one.
	if h.Config.RestoreID != "" {
		settled, err := h.Store.SettledRestore(ctx)
		if err != nil {
			return fmt.Errorf("host: failed to read the last restore settled: %w", err)
		}
		if settled != h.Config.RestoreID {
			if err = h.Connector.SettleRestored(ctx); err != nil {
				return fmt.Errorf("host: failed to settle the restored commands: %w", err)
			}
			if err = h.Store.SetSettledRestore(ctx, h.Config.RestoreID); err != nil {
				return fmt.Errorf("host: failed to record the restore as settled: %w", err)
			}
		}
	}
	if err = h.Connector.RecoverCommands(ctx); err != nil {
		return fmt.Errorf("host: failed to recover interrupted commands: %w", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan struct{})
	h.workerDone = make(chan struct{})
	h.fenceDone = make(chan struct{})
	go func() {
		defer close(h.fenceDone)
		h.watchFence(runCtx)
	}()
	go func() {
		defer close(h.workerDone)
		h.Connector.RunWorker(runCtx)
	}()
	if h.Pusher != nil {
		go func() {
			defer close(h.done)
			h.Pusher.Run(runCtx)
		}()
	} else {
		close(h.done)
	}
	if h.Config.ListenAddr != "" {
		listener, err := net.Listen("tcp", h.Config.ListenAddr)
		if err != nil {
			return fmt.Errorf("host: failed to listen: %w", err)
		}
		h.listener = listener
		srv := &server.Server{Token: h.Config.InternalToken, Handler: h.Connector, Browsers: h.Connector, Media: h.Connector.Media, Log: h.Config.Log.With().Str("component", "server").Logger()}
		if h.Config.Signin != nil {
			srv.Refuse = signin.FromBrowser(h.Config.Signin.URL)
		}
		h.httpServer = &http.Server{Handler: srv.Routes(), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := h.httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				h.Config.Log.Err(err).Msg("Command server stopped")
			}
		}()
	}
	return nil
}

// Addr is the command server's listening address.
func (h *Host) Addr() string {
	if h.listener == nil {
		return ""
	}
	return h.listener.Addr().String()
}

// Stop shuts everything down. A second call, even while the first is still stopping, does
// nothing.
func (h *Host) Stop() {
	if h.stopping.CompareAndSwap(false, true) {
		h.stop()
	}
}

func (h *Host) stop() {
	if h.httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = h.httpServer.Shutdown(ctx)
		cancel()
	}
	// bridgev2's post-start work (resending bridge info) uses the database, which bridgev2's stop
	// closes: it is told to stop, and waited for, first.
	if h.postStart != nil {
		h.stopPostStart()
		<-h.postStart
	}
	// The ledger's reconciler uses the database and bridgev2 too: stopped, and waited for, first.
	if h.stopReconcile != nil {
		h.stopReconcile()
		<-h.reconcileDone
	}
	h.Bridge.StopWithTimeout(10 * time.Second)
	if h.cancel != nil {
		h.cancel()
		<-h.done
		<-h.workerDone
		<-h.fenceDone
	}
	_ = h.DB.Close()
}

// watchFence follows the trust service's fence for this host's network (core mode): fenced,
// the host scope closes (its leases drained, then revoked, within 12 s) and every effect is
// refused; lifted, it opens again, unless an operation never acknowledged its revocation (stuck
// until the process is replaced, 3d's `bridge-fence recover`). The gate also reads the fence
// with every check, so a fence holds even before the watcher sees it.
func (h *Host) watchFence(ctx context.Context) {
	if h.trust == nil {
		return
	}
	every := h.Config.FencePoll
	if every <= 0 {
		every = time.Second
	}
	gate := effect.Process()
	log := h.Config.Log.With().Str("component", "fence").Logger()
	var closing atomic.Bool
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		fenced, err := h.trust.Fenced(ctx, h.Config.Network)
		if err != nil {
			continue
		}
		state, stuck := gate.Fence.State(effect.HostScope)
		switch {
		case fenced && state == effect.Open && closing.CompareAndSwap(false, true):
			go func() {
				defer closing.Store(false)
				res := gate.Fence.Start(effect.HostScope)
				log.Info().Int("drained", res.Drained).Int("revoked", res.Revoked).Bool("stuck", res.Stuck).
					Dur("took", res.Took).Msg("Fenced: every effect is refused until the fence lifts")
			}()
		case !fenced && state == effect.Fenced && !closing.Load():
			if stuck {
				continue
			}
			if err := gate.Fence.Lift(effect.HostScope); err == nil {
				log.Info().Msg("The fence lifted")
			}
		}
	}
}
