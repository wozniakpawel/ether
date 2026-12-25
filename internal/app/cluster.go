package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/onair"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
)

// Cluster membership as seen by the plex.tv publisher.
const (
	// memberPoll is how often the leader re-reads membership for the
	// published connection union (join/leave events also trigger a read).
	memberPoll = 2 * time.Second
	// Withdraw addresses on the same heartbeat window used for cluster
	// routing, including after an abrupt exit without a leave event.
	memberGrace = clusterLiveAfter
	// healthSampleInterval matches notify.Service.Run's health sampling.
	healthSampleInterval = 30 * time.Second
	// clusterLiveAfter matches cluster.Options.LiveAfter's default.
	clusterLiveAfter = 20 * time.Second
)

// buildCluster loads this node's identity and selects the runtime for the
// configured topology: Solo schedules local work, Postgres coordinates nodes.
func (a *App) buildCluster(dialect store.Dialect) error {
	id, err := cluster.LoadIdentity(a.opts.DataDir)
	if err != nil {
		return err
	}
	server := a.cfg.Get().Server
	local := cluster.Local{Identity: id, Version: a.opts.Version, Addrs: a.nodeAddrs, Caps: a.nodeCaps, Load: a.nodeLoad,
		Roles: slices.Clone(server.NodeRoles), InternalAddress: server.InternalAddress, InternalAddressFunc: a.privateInternalAddress,
		// ProtocolVersion stays zero until a compatible private service is
		// registered and usable; an address alone is not remote capability.
		Protocol: a.privateProtocol,
		Draining: a.nodeDraining, Migrations: store.KnownMigrations()}
	log := a.log.With("component", "cluster")
	a.peers = &peerSet{}
	a.egress = &egressIP{}
	if dialect != store.Postgres || a.dbConfig.Mode == config.DatabaseModeStandalone {
		a.cluster = a.installCluster(cluster.NewSolo(local, log))
		return nil
	}
	a.clusterFatal = make(chan error, 1)
	var clockBound time.Duration
	var clockKnown bool
	if p := a.deployment; p != nil {
		clockBound = time.Duration(p.settings.ClockSkewMillis) * time.Millisecond
		clockKnown = p.settings.ClockBoundKnown
	}
	pg, err := cluster.NewPostgres(cluster.Options{
		ClockSkew: clockBound, ClockBoundKnown: clockKnown,
		DB: a.db, Local: local, Logger: log,
		IdentityPath: filepath.Join(a.opts.DataDir, cluster.NodeFile),
		// A clone of this node (copied node.json) is running: stop serving.
		OnFatal: func(err error) {
			select {
			case a.clusterFatal <- err:
			default:
			}
		},
	})
	if err != nil {
		return err
	}
	a.cluster = a.installCluster(pg)
	// Registered after the database closer, so it runs first: leave the
	// cluster (drop the heartbeat row, release leadership) while the
	// database is still open.
	a.closers = append(a.closers, func() { _ = pg.Close() })
	return nil
}

// installCluster is the one place a.cluster is chosen. It is set once,
// before anything that reads it (handlers, problem watchers, leader work)
// starts, and never replaced afterwards, so readers need no lock. A test
// fixture may stand in for the runtime here, never later.
func (a *App) installCluster(c cluster.Cluster) cluster.Cluster {
	if a.opts.fixtureCluster != nil {
		return a.opts.fixtureCluster(c)
	}
	return c
}

// clusterStartRetryMin / Max bound the backoff while joining the cluster
// fails at startup.
var (
	clusterStartRetryMin = time.Second
	clusterStartRetryMax = 30 * time.Second
	clusterStartBudget   = 2 * time.Minute
)

// startCluster joins the cluster, retrying failures other than a
// duplicate node identity (the database became unreachable between
// opening it and joining). A node that gave up after one failed attempt
// would serve without heartbeats, leadership or the event bus until it was
// restarted, so singleton work would never run on it; like the database
// wait in New, nothing listens meanwhile. A bounded startup budget provides
// a clear error if membership cannot be established.
func (a *App) startCluster(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, clusterStartBudget)
	defer cancel()
	wait := clusterStartRetryMin
	for attempt := 1; ; attempt++ {
		err := a.cluster.Start(ctx)
		if err == nil && ctx.Err() != nil {
			return fmt.Errorf("cluster: could not establish owned heartbeat: %w", ctx.Err())
		}
		if err == nil || errors.Is(err, cluster.ErrDuplicateNode) {
			return err
		}
		if ctx.Err() != nil {
			return fmt.Errorf("cluster: could not establish owned heartbeat: %w", ctx.Err())
		}
		a.log.Warn("cluster: could not join; retrying", "attempt", attempt, "retry", wait, "err", err)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("cluster: could not establish owned heartbeat: %w", ctx.Err())
		case <-t.C:
		}
		wait = min(wait*2, clusterStartRetryMax)
	}
}

// clustered reports whether this node shares a PostgreSQL database with
// other nodes.
func (a *App) clustered() bool {
	return a.cluster != nil && a.cluster.Mode() == cluster.ModePostgres
}

// clusterNodeID is the ID components tag node-owned shared rows with when
// clustered; empty on a standalone server, which keeps their standalone
// behaviour.
func (a *App) clusterNodeID() string {
	if !a.clustered() {
		return ""
	}
	return a.cluster.Self().ID
}

// clusterNode is the cluster surface handed to components that share
// sessions, queues, notifications and cache invalidations; nil (an untyped
// nil interface) on a standalone server, which keeps them in-process.
func (a *App) clusterNode() clusterbus.Node {
	if !a.clustered() {
		return nil
	}
	return clusterbus.FromCluster(a.cluster)
}

// describeLiveGroup describes a live TV viewing unit for other nodes'
// status pages.
func (a *App) describeLiveGroup(group string) *core.PlaySession {
	if a.livetv == nil {
		return nil
	}
	for _, s := range a.livetv.ViewingSessions() {
		if s.ID == group {
			return s
		}
	}
	return nil
}

// nodeAddrs is this node's own publishable connection URIs (heartbeated).
func (a *App) nodeAddrs(ctx context.Context) []string {
	if a.registrar == nil || a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		return nil
	}
	return a.registrar.NodeURIs(ctx)
}

func (a *App) nodeCaps() cluster.Caps {
	cfg := a.cfg.Get()
	caps := cluster.Caps{
		LiveTVPlacement:        true,
		Weight:                 cfg.Server.ClusterWeight,
		EgressIP:               a.egress.get(),
		WebPlayers:             a.nodeWebPlayers(cfg),
		AcceptRemoteTranscodes: cfg.Transcode.AcceptRemoteTranscodes && !a.autoPrivateLoopbackBlocked(*cfg),
	}
	if cfg.Transcode.VideoTranscodingOff() {
		caps.VideoTranscoding = "off"
	}
	if a.transcoder != nil {
		caps.Transcode, caps.HWAccel = true, a.transcoder.CurrentHWAccel().Name
		caps.HardwareDevices = a.transcoder.HardwareDevices()
		caps.HardwareEncoderWorking = a.transcoder.WorkingHardwareEncoder()
	}
	if a.deployment != nil && a.deployment.encoder != nil {
		caps.Transcode = true
		caps.HWAccel = a.deployment.encoder.HWAccel().Name
		caps.HardwareDevices = a.deployment.encoder.HardwareDevices()
		if a.transcoder == nil {
			caps.HardwareEncoderWorking = a.deployment.encoder.WorkingHardwareEncoder()
		}
	}
	// Every node serving Live TV says so, including full servers standing in
	// for an unavailable dedicated node. Requests are only ever sent to a
	// node with the Live TV role (findLiveTVWorker).
	if a.livetv != nil && a.clustered() && a.liveTVWorkAllowed() {
		caps.LiveTVWorker = true
		caps.LiveTVSessions, caps.LiveTVRecordings = a.livetv.ActiveWork()
	}
	caps.LiveTVWaiting = a.liveTVLockWait.Load()
	caps.Diagnostics = a.nodeDiagnostics()
	if a.onair != nil {
		caps.OnAirAssets = onair.AssetFilesVersion
	}
	return caps
}

func (a *App) nodeLoad() int {
	if a.livetv != nil && a.cfg.Get().Server.NodeRoles.Has(config.RoleLiveTV) {
		sessions, _ := a.livetv.ActiveWork()
		return sessions
	}
	if a.brokerPlayback != nil {
		return len(a.brokerPlayback.Sessions())
	}
	if a.playback == nil {
		return 0
	}
	return len(a.playback.Sessions())
}

// somebodyWatches is the question of background work that makes way for a
// viewer. A download has a session too and can run for hours, but nobody waits
// for its next second. Work that reads from the same accounts and drives in
// bulk, or rewrites the database, asks for every session instead.
func (a *App) somebodyWatches() bool {
	return a.playback != nil && slices.ContainsFunc(a.playback.Sessions(), func(p *core.PlaySession) bool { return !p.Client.Download })
}

// peerSet caches the other live nodes' URIs for the registrar, which reads
// it on every publish without touching the database.
type peerSet struct {
	mu   sync.Mutex
	uris []string
}

func (p *peerSet) get() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.uris)
}

// set stores uris and reports whether they changed.
func (p *peerSet) set(uris []string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if slices.Equal(p.uris, uris) {
		return false
	}
	p.uris = slices.Clone(uris)
	return true
}

// refreshPeers re-reads membership; on a database error the last known
// peers stay published.
func (a *App) refreshPeers(ctx context.Context) bool {
	nodes, err := a.cluster.AllNodes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Debug("cluster: read members", "err", err)
		}
		return false
	}
	return a.peers.set(cluster.PeerAddrs(nodes, a.cluster.Self().ID, time.Now(), memberGrace))
}

// runRegistrarAsLeader runs the plex.tv registrar (publication, presence,
// friend sync, certificate renewal, reachability) only on the leader. GDM
// discovery, the HTTP listener and port mapping (Registrar.RunPortMapping:
// each node is reached through its own port forward) stay on every node.
func (a *App) runRegistrarAsLeader(ctx context.Context) {
	a.cluster.RunAsLeader(ctx, "plex.tv registrar", func(ctx context.Context) {
		epoch := a.cluster.Epoch()
		a.refreshPeers(ctx)
		a.registrar.ResetLeadership()
		if err := a.registrar.Start(ctx); err != nil {
			a.log.Warn("plex.tv registrar", "err", err)
			return
		}
		defer a.registrar.Stop()
		a.plexRegistrarEpoch.Store(epoch)
		defer func() {
			a.plexRegistrarEpoch.Store(0)
			clearCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_, _ = a.db.ExecContext(clearCtx, `DELETE FROM cluster_plex_status WHERE id=1 AND epoch=?`, epoch)
		}()
		// A new leader republishes at once: the union may have changed
		// while another node was publishing.
		a.registrar.RequestPublish()
		checksDone := make(chan struct{})
		go func() {
			defer close(checksDone)
			a.runClusterRemoteChecks(ctx, plexCheckParticipant, epoch, a.registrar.CheckPlexReachability, nil)
		}()
		a.watchMembers(ctx, epoch)
		<-checksDone
	})
}

// watchMembers republishes when the peer URI union changes: on join/leave
// events and on a slow poll that also catches crashed nodes expiring.
func (a *App) watchMembers(ctx context.Context, epoch int64) {
	poke := make(chan struct{}, 1)
	defer a.cluster.Subscribe(cluster.TopicMembers, func([]byte) {
		select {
		case poke <- struct{}{}:
		default:
		}
	})()
	t := time.NewTicker(memberPoll)
	defer t.Stop()
	statusTick := time.NewTicker(2 * time.Second)
	defer statusTick.Stop()
	var snapshot remoteSnapshot
	for {
		select {
		case <-ctx.Done():
			return
		case <-statusTick.C:
			a.writeRemoteSnapshot(ctx, epoch, &snapshot)
			continue
		case <-t.C:
		case <-poke:
		}
		if a.refreshPeers(ctx) {
			a.registrar.RequestPublish()
		}
	}
}

// sampleHealth raises this node's provider and cache alerts. Clustered
// nodes need it because notification delivery (which samples too) runs
// only on the leader; sampling is edge-triggered, so the leader sampling
// twice is harmless.
func (a *App) sampleHealth(ctx context.Context) {
	t := time.NewTicker(healthSampleInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = a.notifications.SampleHealth(ctx)
		}
	}
}

// clusterStatus is GET /ether/api/cluster/.
type clusterStatus struct {
	LiveTV              *clusterLiveTVStatus `json:"liveTV,omitempty"`
	SelfRuntime         *selfRuntimeStatus   `json:"selfRuntime,omitempty"`
	Engine              string               `json:"engine,omitempty"`
	Mode                string               `json:"mode"`
	Self                cluster.Node         `json:"self"`
	Leader              string               `json:"leader,omitempty"` // leader node ID, when known
	Epoch               int64                `json:"epoch"`            // this node's leader epoch (0 unless leading)
	Nodes               []cluster.Node       `json:"nodes"`            // every recorded node, with liveness
	Health              *cluster.Health      `json:"health,omitempty"`
	Error               string               `json:"error,omitempty"`
	DeploymentManaged   bool                 `json:"deploymentManaged,omitempty"`
	SelfUpdateSupported bool                 `json:"selfUpdateSupported,omitempty"`
	Upgrade             *UpgradeSummary      `json:"upgrade,omitempty"`
	// Warnings are cluster conditions the owner should act on.
	Warnings []string `json:"warnings,omitempty"`
	// Database is this node's shared-database connectivity (clustered
	// nodes only).
	Database *databaseHealth `json:"database,omitempty"`
}

func (a *App) clusterHandler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		st := clusterStatus{Mode: a.cluster.Mode(), Engine: a.dbConfig.Driver, Self: a.cluster.Self(), Epoch: a.cluster.Epoch()}
		st.Self.Draining = a.nodeDraining()
		st.SelfRuntime = a.selfRuntimeSnapshot(st.Self)
		st.DeploymentManaged = a.deployment != nil && !a.deployment.autoManaged
		st.SelfUpdateSupported = a.updates != nil && a.updates.mgr != nil && a.updates.mgr.Status().Capability == updater.CapabilitySelfApply
		if a.cfg != nil {
			st.Self.Caps.Weight = a.cfg.Get().Server.ClusterWeight
		}
		// Bounded so the page still answers (with the database state)
		// while the database is unreachable.
		nctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		nodes, err := a.cluster.AllNodes(nctx)
		if err != nil {
			st.Error = err.Error()
		}
		st.Nodes = nodes
		if a.clustered() && a.cfg != nil {
			placement := describeLiveTVPlacement(nodes, a.cfg.Get().LiveTV.NodeID, time.Now())
			if err != nil {
				// Without membership nothing is known about placement.
				placement = clusterLiveTVStatus{NodeID: placement.NodeID, ServedBy: []string{}, State: "unknown"}
			}
			st.LiveTV = &placement
		}
		if st.Nodes == nil {
			st.Nodes = []cluster.Node{}
		}
		for _, n := range st.Nodes {
			if n.Leader {
				st.Leader = n.ID
			}
		}
		if a.clustered() && a.db != nil {
			holder, _ := (&cluster.UpdateLease{DB: a.db, NodeID: st.Self.ID}).Holder(nctx)
			unknown, _ := store.UnknownApplied(nctx, a.db)
			summary := ClusterUpgradeSummary(st.Nodes, holder, len(unknown) > 0)
			st.Upgrade = &summary
		}
		if w := egressWarning(st.Nodes); w != "" {
			st.Warnings = append(st.Warnings, w)
		}
		if w := versionWarning(st.Nodes); w != "" {
			st.Warnings = append(st.Warnings, w)
		}
		if pg, ok := a.cluster.(*cluster.Postgres); ok {
			h := pg.Health()
			st.Health = &h
		}
		if a.dbAvail != nil {
			db := a.databaseHealth()
			st.Database = &db
			if db.Message != "" {
				st.Warnings = append(st.Warnings, db.Message)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st)
	})
	mux.Handle("GET /console", a.clusterConsoleHandler())
	mux.Handle("/node", a.clusterManageHandler())
	mux.HandleFunc("PATCH /live-tv", a.setClusterLiveTVPlacement)
	mux.Handle("DELETE /nodes/{id}", a.removeOfflineNodeHandler())
	mux.Handle("GET /nodes/{id}/control", a.nodeControlHandler())
	mux.Handle("GET /nodes/{id}/role-preflight", a.nodeRolePreflightHandler())
	mux.Handle("POST /nodes/{id}/control", a.nodeControlHandler())
	setup := a.clusterSetupHandler()
	mux.Handle("/setup", setup)
	mux.Handle("/setup/", setup)
	settings := a.clusterSettingsHandler()
	mux.Handle("/settings", settings)
	mux.Handle("/join-tokens", settings)
	mux.Handle("/join-tokens/", settings)
	return mux
}

func (a *App) removeOfflineNodeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		fail := func(status int, code string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code}})
		}
		if access, ok := admin.RequestAccess(r.Context()); !ok || !access.Owner {
			fail(http.StatusUnauthorized, "owner_required")
			return
		}
		if !a.clustered() || a.cfg == nil || !a.cfg.Get().SetupComplete {
			fail(http.StatusConflict, "not_clustered")
			return
		}
		id := strings.TrimSpace(r.PathValue("id"))
		if id == "" || len(id) > 128 {
			fail(http.StatusBadRequest, "target_required")
			return
		}
		if id == a.cluster.Self().ID {
			fail(http.StatusConflict, "cannot_remove_self")
			return
		}
		remover, ok := a.cluster.(interface {
			RemoveOfflineNode(context.Context, string) error
		})
		if !ok {
			fail(http.StatusServiceUnavailable, "membership_unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		err := remover.RemoveOfflineNode(ctx, id)
		if err != nil {
			switch {
			case errors.Is(err, cluster.ErrNodeStillLive):
				fail(http.StatusConflict, "node_still_live")
			case errors.Is(err, cluster.ErrNodeNotFound):
				fail(http.StatusNotFound, "node_not_found")
			default:
				fail(http.StatusServiceUnavailable, "membership_unavailable")
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}

// clusterLoginLock serialises indexer-site logins across nodes, so one
// node logs in while the others wait and then reuse the shared session.
func (a *App) clusterLoginLock(ctx context.Context, key string) (func(), error) {
	unlock, err := store.SessionLock(ctx, a.db, "cardigann-login:"+key)
	if err != nil {
		return nil, err
	}
	if unlock == nil {
		return func() {}, nil
	}
	return unlock, nil
}
