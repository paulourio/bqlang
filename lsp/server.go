package lsp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

const (
	serverName             = "bqpls"
	defaultServerVersion   = "dev"
	semanticRefreshPeriod  = 5 * time.Second
	maxCommandQueueLen     = 2048
	maxSyncCommandQueueLen = 4096
	maxConcurrentRequests  = 64
	maxWarnedEntries       = 1024
)

var (
	errCancelledByClient = errors.New("request cancelled by client")
	errSyncOverflow      = errors.New("document sync queue full, restart the session to resynchronize")
)

type serverLifecycleState uint8

const (
	stateUninitialized serverLifecycleState = iota
	stateInitialized
	stateShutdown
)

// ServerOptions configures a bqpls LSP Server instance.
type ServerOptions struct {
	// ConfigPath points to an explicit configuration file. When empty, the
	// server discovers .bqlang/config.toml upward from each document's directory;
	// see docs/config.md.
	ConfigPath string

	// Loader, when non-nil, resolves configuration instead of a server-owned
	// loader built from ConfigPath, so an embedding application and the server
	// share one cache and always agree.
	Loader *bqconfig.Loader

	// Logger receives structured server logs. When nil, logs are discarded.
	Logger *slog.Logger

	// Version is reported in InitializeResult.ServerInfo.Version (default "dev").
	Version string

	// StoreOptions are appended when the server creates catalog stores.
	StoreOptions []catalog.StoreOption

	// Store, when non-nil, is used as the default catalog store instead of
	// creating one. The server does not Close an injected Store; documents whose
	// configuration selects a different catalog (offline, credentials) may
	// still get their own server-owned stores.
	Store *catalog.Store

	// TokenProvider, when non-nil, replaces the default ADC→gcloud chain for
	// every RestClient the server creates (metadata fetches and dry runs).
	TokenProvider catalog.TokenProvider

	// DefaultLSPOptions, when non-nil, replaces bqconfig.DefaultLSPOptions()
	// as the base configuration when no configuration file is found.
	DefaultLSPOptions *bqconfig.LSPOptions
}

type openDocState struct {
	uri                         string
	version                     int
	contentGen                  uint64
	diagnosticsEnabled          bool
	semanticRecheckAfterSeconds int
	recheckedGen                uint64
	recheckedSpans              []syntax.ByteSpan
	recheckedCount              int
	recheckedCapped             bool
	costStatusBarEnabled        bool
	hasPublishedCost            bool
	costDryRunDebounceMs        int
	storeKey                    string
	costKey                     string
	store                       *catalog.Store
}

func (d *openDocState) resetRecheckState() {
	d.recheckedGen = 0
	d.recheckedSpans = nil
	d.recheckedCount = 0
	d.recheckedCapped = false
}

type inflightEntry struct {
	cancel context.CancelCauseFunc
}

type queueItemKind uint8

const (
	queueItemInbound queueItemKind = iota
	queueItemRefresh
	queueItemCostRefresh
)

type queuedMessage struct {
	itemKind  queueItemKind
	msg       RPCMessage
	kind      MessageKind
	idKey     string
	uri       string                       // didChange target, for coalescing
	didChange *DidChangeTextDocumentParams // pre-decoded didChange params for tail coalescing
	reqCtx    context.Context              //nolint:containedctx // per-request cancellation context created on readLoop
	reqCancel context.CancelCauseFunc
	done      chan struct{}
}

type queuePushResult uint8

const (
	queuePushed queuePushResult = iota
	queueClosed
	queueFull
)

type commandQueue struct {
	mu         sync.Mutex
	cond       *sync.Cond
	items      []queuedMessage
	head       int
	maxLen     int
	maxSyncLen int
	didChanges map[string]int
	closed     bool
}

func newCommandQueue() *commandQueue {
	return newBoundedCommandQueue(maxCommandQueueLen)
}

func newBoundedCommandQueue(maxLen int) *commandQueue {
	if maxLen <= 0 {
		maxLen = maxCommandQueueLen
	}

	return newBoundedCommandQueueWithSyncLimit(maxLen, max(maxLen*4, maxSyncCommandQueueLen))
}

func newBoundedCommandQueueWithSyncLimit(maxLen, maxSyncLen int) *commandQueue {
	if maxLen <= 0 {
		maxLen = maxCommandQueueLen
	}
	if maxSyncLen < maxLen {
		maxSyncLen = maxLen
	}

	q := &commandQueue{
		maxLen:     maxLen,
		maxSyncLen: maxSyncLen,
		didChanges: make(map[string]int),
	}
	q.cond = sync.NewCond(&q.mu)

	return q
}

func (q *commandQueue) Push(item queuedMessage) queuePushResult {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.closed {
		return queueClosed
	}

	if len(q.items)-q.head >= q.maxLen {
		return queueFull
	}

	q.items = append(q.items, item)
	if item.uri != "" {
		q.didChanges[item.uri]++
	}
	q.cond.Signal()

	return queuePushed
}

// PushSync enqueues a document-synchronization notification (didOpen,
// didChange, didClose, didSave) past the regular maxLen cap, up to maxSyncLen.
// Adjacent didChange notifications for the same URI at the tail of the queue
// are coalesced in place (bounded by maxCoalescedDidChanges /
// maxCoalescedDidChangeBytes) so bursts stay bounded while preserving exact
// edit order.
func (q *commandQueue) PushSync(item queuedMessage) queuePushResult {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.closed {
		return queueClosed
	}

	if item.didChange != nil && item.uri != "" && len(q.items) > q.head {
		tail := &q.items[len(q.items)-1]
		if tail.didChange != nil && tail.uri == item.uri {
			if mergeDidChangeParams(tail.didChange, item.didChange) {
				return queuePushed
			}
		}
	}

	if q.maxSyncLen > 0 && len(q.items)-q.head >= q.maxSyncLen {
		return queueFull
	}

	q.items = append(q.items, item)
	if item.uri != "" {
		q.didChanges[item.uri]++
	}
	q.cond.Signal()

	return queuePushed
}

func (q *commandQueue) Pop() (queuedMessage, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	for len(q.items)-q.head == 0 && !q.closed {
		q.cond.Wait()
	}

	if len(q.items)-q.head == 0 {
		return queuedMessage{}, false
	}

	item := q.items[q.head]
	q.items[q.head] = queuedMessage{}
	q.head++

	if item.uri != "" {
		if q.didChanges[item.uri] <= 1 {
			delete(q.didChanges, item.uri)
		} else {
			q.didChanges[item.uri]--
		}
	}

	if q.head == len(q.items) {
		q.items = nil
		q.head = 0
	} else if q.head >= 64 && q.head*2 >= len(q.items) {
		n := copy(q.items, q.items[q.head:])
		clear(q.items[n:])
		q.items = q.items[:n]
		q.head = 0
	}

	return item, true
}

func (q *commandQueue) Close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *commandQueue) DrainAndClose() []queuedMessage {
	q.mu.Lock()
	q.closed = true
	rem := q.items[q.head:]
	q.items = nil
	q.head = 0
	clear(q.didChanges)
	q.cond.Broadcast()
	q.mu.Unlock()

	return rem
}

type storeCreateCall struct {
	done  chan struct{}
	store *catalog.Store
}

// Server implements a concurrent JSON-RPC 2.0 / LSP 3.17 language server for BigQuery SQL and Jinja2/dbt.
type Server struct {
	opts              ServerOptions
	defaultLSPOptions *bqconfig.LSPOptions
	logger            *slog.Logger
	loader            *bqconfig.Loader
	warnedMu          sync.Mutex
	warned            map[string]bool
	engine            *analysis.Engine

	storesMu      sync.Mutex
	stores        map[string]*catalog.Store
	storeCreating map[string]*storeCreateCall
	ownedStores   []*catalog.Store
	storeUnsubs   map[*catalog.Store][]func()
	defaultStore  *catalog.Store
	storesClosed  bool

	diagMu           sync.Mutex
	costMu           sync.Mutex
	docsMu           sync.RWMutex
	docs             map[string]*openDocState
	rootDir          string
	clientLSP        *bqconfig.LSPOptions
	clientLSPDefined bqconfig.LSPDefinedFields
	// clientLint holds the client's lint selection; the folder's [lint]
	// table takes precedence over it (bqconfig.ResolveRule).
	clientLint        *bqconfig.LintOptions
	clientLintDefined bqconfig.LintDefinedFields

	stateMu                sync.Mutex
	lifecycle              serverLifecycleState
	shutdownReceived       atomic.Bool
	exitReceived           atomic.Bool
	refreshSupport         atomic.Bool
	codeLensRefreshSupport atomic.Bool
	watchSupport           atomic.Bool
	relativeWatchSupport   atomic.Bool
	sigLabelOffsetSupport  atomic.Bool
	clientFeatures         atomic.Pointer[clientFeatures]

	inflightMu sync.Mutex
	inflight   map[string]inflightEntry
	reqSem     chan struct{}

	refreshCh     chan struct{}
	pullRefreshCh chan struct{}
	costRefreshCh chan struct{}

	dryRunTimersMu     sync.Mutex
	dryRunTimers       map[string]*time.Timer
	dryRunTimersClosed bool
	dryRunTimersWG     sync.WaitGroup

	recheckDelayNs      atomic.Int64
	recheckTimersMu     sync.Mutex
	recheckTimers       map[string]*semanticRecheckEntry
	recheckTimersClosed bool
	recheckTimersWG     sync.WaitGroup

	watchRegMu     sync.Mutex
	watchRegClosed bool
	watchRegCancel []context.CancelFunc
	watchRegWG     sync.WaitGroup

	catalogSearchMu     sync.Mutex
	catalogSearchClosed bool
	catalogSearchSeq    uint64
	catalogSearchCancel context.CancelFunc
	catalogSearchKey    string
	catalogSearchURI    string
	catalogSearchDone   map[string]time.Time
	catalogSearchWG     sync.WaitGroup

	serveMu     sync.Mutex
	serveCancel context.CancelFunc
	serving     bool
	closed      bool

	// desynced maps each URI whose text the server rejected (an edit or an
	// open past the document limit) to the latest version the client sent
	// for it. Such a document is closed in the engine and absent from docs,
	// so every request treats it as not open, until didOpen, a change with
	// a full replacement or a didSave with text restores it. An entry exists
	// only for a URI the client opened and is removed at didClose or a
	// successful reopen, so docs and desynced together hold at most one
	// entry per open URI. Guarded by docsMu.
	desynced map[string]int

	// testBeforeDiagSend, when set by a test, runs in publishDocDiagnostics
	// right before the notification is sent.
	testBeforeDiagSend func(uri string)
}

// NewServer creates a Server with a shared bqconfig.Loader, default catalog.Store,
// and incremental analysis.Engine.
func NewServer(opts ServerOptions) (*Server, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	if opts.Version == "" {
		opts.Version = defaultServerVersion
	}

	opts.Logger = logger

	var defaultLSPOpts *bqconfig.LSPOptions
	if opts.DefaultLSPOptions != nil {
		if err := opts.DefaultLSPOptions.Validate(); err != nil {
			return nil, fmt.Errorf("NewServer default LSP options: %w", err)
		}

		defaultLSPOpts = bqconfig.CloneOrDefaultLSPOptions(opts.DefaultLSPOptions)
	}

	loader := opts.Loader
	if loader == nil {
		var err error
		if loader, err = bqconfig.NewLoader(opts.ConfigPath); err != nil {
			return nil, fmt.Errorf("NewServer config loader: %w", err)
		}
	}

	s := &Server{
		opts:              opts,
		defaultLSPOptions: defaultLSPOpts,
		logger:            logger,
		loader:            loader,
		stores:            make(map[string]*catalog.Store),
		storeCreating:     make(map[string]*storeCreateCall),
		storeUnsubs:       make(map[*catalog.Store][]func()),
		docs:              make(map[string]*openDocState),
		desynced:          make(map[string]int),
		inflight:          make(map[string]inflightEntry),
		reqSem:            make(chan struct{}, maxConcurrentRequests),
		refreshCh:         make(chan struct{}, 1),
		pullRefreshCh:     make(chan struct{}, 1),
		costRefreshCh:     make(chan struct{}, 1),
		dryRunTimers:      make(map[string]*time.Timer),
		recheckTimers:     make(map[string]*semanticRecheckEntry),
	}

	defaultCfg := s.loadInitialDefaultConfig()
	initLSPOpts := defaultCfg.LSP
	if opts.Store != nil && opts.ConfigPath == "" {
		initLSPOpts = s.baseLSPOptions()
	}

	defaultStore, err := s.initDefaultStore(opts.ConfigPath != "", initLSPOpts)
	if err != nil {
		return nil, err
	}

	eng, err := analysis.NewEngine(defaultStore, initLSPOpts)
	if err != nil {
		_ = s.closeOwnedStores()

		return nil, fmt.Errorf("NewServer analysis engine: %w", err)
	}

	s.defaultStore = defaultStore
	s.engine = eng

	return s, nil
}

func (s *Server) baseLSPOptions() *bqconfig.LSPOptions {
	return bqconfig.CloneOrDefaultLSPOptions(s.defaultLSPOptions)
}

func (s *Server) loadInitialDefaultConfig() *bqconfig.LoadedConfig {
	loaded := cloneLoadedConfig(s.normalizeLoadedConfig(loadInitialDefaultConfig(s.loader, s.logger)))
	s.applyServerDefaultLSPFallback(loaded)

	return loaded
}

func loadInitialDefaultConfig(loader *bqconfig.Loader, logger *slog.Logger) *bqconfig.LoadedConfig {
	cfg, err := loader.ConfigFor("", true)
	if err == nil && cfg != nil {
		return cfg
	}

	if err != nil {
		logger.Warn("failed to load initial config; using defaults", slog.Any("error", err))
	}

	return &bqconfig.LoadedConfig{
		PrintOptions: formatter.DefaultPrintOptions(),
		LSP:          bqconfig.DefaultLSPOptions(),
		Lint:         bqconfig.DefaultLintOptions(),
	}
}

func (s *Server) buildStoreOptions() []catalog.StoreOption {
	extra := 1
	if s.opts.TokenProvider != nil {
		extra++
	}

	storeOpts := make([]catalog.StoreOption, 0, len(s.opts.StoreOptions)+extra)
	storeOpts = append(storeOpts, catalog.WithLogger(s.logger))
	if s.opts.TokenProvider != nil {
		storeOpts = append(storeOpts, catalog.WithRestOptions(catalog.WithTokenProvider(s.opts.TokenProvider)))
	}
	storeOpts = append(storeOpts, s.opts.StoreOptions...)

	return storeOpts
}

func (s *Server) subscribeStoreLocked(st *catalog.Store) {
	if st == nil {
		return
	}

	s.storeUnsubs[st] = append(
		s.storeUnsubs[st],
		st.Subscribe(s.onCatalogUpdate),
		st.SubscribeDryRun(s.onDryRunUpdate),
	)
}

func (s *Server) initDefaultStore(explicit bool, lspOpts *bqconfig.LSPOptions) (*catalog.Store, error) {
	if s.opts.Store != nil {
		s.stores[storeCacheKey(s.baseLSPOptions())] = s.opts.Store
		s.stores[storeCacheKey(lspOpts)] = s.opts.Store
		s.subscribeStoreLocked(s.opts.Store)

		return s.opts.Store, nil
	}

	storeOpts := s.buildStoreOptions()
	store, err := catalog.NewStore(lspOpts, storeOpts...)
	if err != nil && !explicit {
		s.logger.Warn("failed to create initial catalog store; falling back to defaults", slog.Any("error", err))
		lspOpts = s.baseLSPOptions()
		store, err = catalog.NewStore(lspOpts, storeOpts...)
	}

	if err != nil {
		return nil, fmt.Errorf("NewServer catalog store: %w", err)
	}

	s.stores[storeCacheKey(lspOpts)] = store
	s.ownedStores = append(s.ownedStores, store)
	s.subscribeStoreLocked(store)

	return store, nil
}

// Serve runs the JSON-RPC 2.0 / LSP 3.17 event loop over r and w until ctx is
// canceled, Close is called, EOF is reached, or exit is processed.
//
// When aborting Serve via context cancellation or Close on a blocking io.Reader
// such as io.Pipe, callers should also close the write end of the pipe so the
// internal frame-reader goroutine exits immediately.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	serveCtx, serveCancel := context.WithCancel(ctx)
	refreshCtx, refreshCancel := context.WithCancel(serveCtx)

	s.serveMu.Lock()
	if s.closed {
		s.serveMu.Unlock()
		refreshCancel()
		serveCancel()

		return nil
	}
	if s.serving {
		s.serveMu.Unlock()
		refreshCancel()
		serveCancel()

		return errors.New("lsp.Server.Serve: already serving")
	}
	s.serving = true
	s.serveCancel = serveCancel
	s.serveMu.Unlock()

	defer func() {
		s.serveMu.Lock()
		s.serving = false
		s.serveCancel = nil
		s.serveMu.Unlock()
	}()

	tr := NewTransport(r, w)
	cmdQueue := newCommandQueue()

	var (
		dispatchWG sync.WaitGroup
		workerWG   sync.WaitGroup
		refreshWG  sync.WaitGroup
	)

	refreshWG.Add(1)
	go s.runRefreshWorker(refreshCtx, tr, cmdQueue, &refreshWG)

	dispatchWG.Add(1)
	go s.runDispatcher(serveCtx, tr, cmdQueue, &dispatchWG, &workerWG, refreshCancel)

	readErr := s.runReadLoop(serveCtx, tr, cmdQueue, serveCancel, refreshCancel)

	// No client responses can arrive once the read loop ends. Wake pending
	// requests and reject new ones before waiting for workers to drain.
	tr.FailPending(ErrTransportClosed)
	s.cancelAllDryRunTimers()
	s.cancelAllSemanticRecheckTimers()
	abort := s.exitReceived.Load() || errors.Is(readErr, errSyncOverflow)
	if abort {
		refreshCancel()
		serveCancel()
		s.cancelAllInflight(errCancelledByClient)
		releaseQueuedRequests(cmdQueue.DrainAndClose())
	} else {
		// On EOF or context cancellation, let queued commands finish.
		cmdQueue.Close()
	}
	dispatchWG.Wait()
	workerWG.Wait()

	refreshCancel()
	serveCancel()
	refreshWG.Wait()
	s.waitBackgroundTasks()
	_ = s.closeOwnedStores()

	if abort {
		if readErr == nil && !s.shutdownReceived.Load() {
			return ErrExitedWithoutShutdown
		}
		return readErr
	}

	if readErr != nil && !errors.Is(readErr, io.EOF) {
		if errors.Is(readErr, context.Canceled) && ctx.Err() == nil && s.isClosed() {
			return nil
		}

		return readErr
	}

	return ctx.Err()
}

func (s *Server) isClosed() bool {
	s.serveMu.Lock()
	closed := s.closed
	s.serveMu.Unlock()

	return closed
}

// Close cancels active serving, unsubscribes from all catalog stores, and closes
// all server-owned catalog stores (leaving any injected ServerOptions.Store open).
// It is safe to call multiple times and must not be called from Store callbacks.
func (s *Server) Close() error {
	s.serveMu.Lock()
	if s.closed {
		s.serveMu.Unlock()

		return nil
	}
	s.closed = true
	cancel := s.serveCancel
	s.serveMu.Unlock()

	s.cancelAllDryRunTimers()
	s.cancelAllSemanticRecheckTimers()

	if cancel != nil {
		cancel()
	}

	s.waitBackgroundTasks()

	return s.closeOwnedStores()
}

func (s *Server) waitBackgroundTasks() {
	s.watchRegMu.Lock()
	s.watchRegClosed = true
	cancels := s.watchRegCancel
	s.watchRegCancel = nil
	s.watchRegMu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}

	s.watchRegWG.Wait()
	s.stopCatalogSearchWorkers()
	s.dryRunTimersWG.Wait()
	s.recheckTimersWG.Wait()
}

func (s *Server) stopCatalogSearchWorkers() {
	s.catalogSearchMu.Lock()
	s.catalogSearchClosed = true
	cancel := s.catalogSearchCancel
	s.catalogSearchCancel = nil
	s.catalogSearchKey = ""
	s.catalogSearchURI = ""
	s.catalogSearchDone = nil
	s.catalogSearchMu.Unlock()

	if cancel != nil {
		cancel()
	}

	s.catalogSearchWG.Wait()
}

func (s *Server) closeOwnedStores() error {
	s.storesMu.Lock()
	if s.storesClosed {
		s.storesMu.Unlock()

		return nil
	}

	s.storesClosed = true
	var unsubs []func()
	for st, list := range s.storeUnsubs {
		unsubs = append(unsubs, list...)
		delete(s.storeUnsubs, st)
	}
	stores := slices.Clone(s.ownedStores)
	s.ownedStores = nil
	clear(s.stores)
	s.storesMu.Unlock()

	for _, unsub := range unsubs {
		if unsub != nil {
			unsub()
		}
	}

	var firstErr error
	for _, st := range stores {
		if st == nil {
			continue
		}

		if err := st.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

func (s *Server) onCatalogUpdate(ref catalog.TableRef) {
	if s.engine != nil {
		s.engine.InvalidateCatalog(ref)
	}

	select {
	case s.refreshCh <- struct{}{}:
	default:
	}
}

func (s *Server) runRefreshWorker(
	ctx context.Context,
	tr *Transport,
	cmdQueue *commandQueue,
	wg *sync.WaitGroup,
) {
	defer wg.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.refreshCh:
			if ctx.Err() != nil || s.currentState() != stateInitialized {
				continue
			}

			s.refreshOpenDocuments(ctx, tr, cmdQueue)
		case <-s.pullRefreshCh:
			if ctx.Err() != nil || s.currentState() != stateInitialized {
				continue
			}

			s.sendWorkspacePullRefresh(ctx, tr)
		case <-s.costRefreshCh:
			if ctx.Err() != nil || s.currentState() != stateInitialized {
				continue
			}

			s.refreshOpenDocCosts(ctx, tr, cmdQueue)
		}
	}
}

func (s *Server) refreshOpenDocuments(ctx context.Context, tr *Transport, cmdQueue *commandQueue) {
	done := make(chan struct{})
	if res := cmdQueue.Push(queuedMessage{
		itemKind: queueItemRefresh,
		done:     done,
	}); res != queuePushed {
		if res == queueFull {
			s.logger.WarnContext(ctx, "dropping diagnostics refresh: command queue full", slog.Int("limit", cmdQueue.maxLen))
		}

		return
	}

	select {
	case <-done:
	case <-ctx.Done():
		return
	}

	s.sendWorkspacePullRefresh(ctx, tr)
}

func (s *Server) sendWorkspacePullRefresh(ctx context.Context, tr *Transport) {
	if ctx.Err() != nil || s.currentState() != stateInitialized {
		return
	}

	if s.refreshSupport.Load() {
		refreshCtx, cancel := context.WithTimeout(ctx, semanticRefreshPeriod)
		if _, err := tr.SendRequest(refreshCtx, "workspace/semanticTokens/refresh", nil); err != nil && ctx.Err() == nil {
			s.logger.DebugContext(ctx, "semanticTokens/refresh request finished", slog.Any("error", err))
		}
		cancel()
	}

	s.sendCodeLensRefresh(ctx, tr)
}

func (s *Server) refreshOpenDocDiagnostics(ctx context.Context, tr *Transport) {
	uris := s.snapshotOpenURIs()
	for _, uri := range uris {
		if ctx.Err() != nil || s.currentState() != stateInitialized {
			return
		}

		if s.publishDocDiagnostics(ctx, tr, uri) {
			s.scheduleSemanticRecheck(uri, true)
		}
		s.publishDocCost(ctx, tr, uri)
	}
}

type frameReadResult struct {
	frame []byte
	err   error
}

func (s *Server) runReadLoop(
	ctx context.Context,
	tr *Transport,
	cmdQueue *commandQueue,
	serveCancel context.CancelFunc,
	activeCancel context.CancelFunc,
) error {
	nextCh := make(chan struct{})
	resCh := make(chan frameReadResult, 1)

	go func() {
		for range nextCh {
			frame, err := tr.ReadFrame()
			resCh <- frameReadResult{frame: frame, err: err}
			if err != nil {
				return
			}
		}
	}()
	defer close(nextCh)

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		nextCh <- struct{}{}

		var res frameReadResult
		select {
		case <-ctx.Done():
			return ctx.Err()
		case res = <-resCh:
		}

		if res.err != nil {
			return res.err
		}

		msg, kind, rpcErr := DecodeRPCMessage(res.frame)
		if rpcErr != nil {
			replyID := errorReplyID(msg.ID)
			if sendErr := tr.SendError(replyID, rpcErr); sendErr != nil {
				return sendErr
			}

			continue
		}

		switch s.routeInboundMessage(ctx, tr, cmdQueue, msg, kind, serveCancel, activeCancel) {
		case readNext:
			continue
		case readExit:
			return nil
		case readSyncOverflow:
			return fmt.Errorf("%w (limit %d)", errSyncOverflow, cmdQueue.maxSyncLen)
		}
	}
}

type readAction uint8

const (
	readNext readAction = iota
	readExit
	readSyncOverflow
)

func (s *Server) routeInboundMessage(
	ctx context.Context,
	tr *Transport,
	cmdQueue *commandQueue,
	msg RPCMessage,
	kind MessageKind,
	serveCancel context.CancelFunc,
	activeCancel context.CancelFunc,
) readAction {
	switch kind {
	case MessageKindResponse:
		tr.DeliverResponse(msg)
		return readNext

	case MessageKindNotification:
		if msg.Method == "$/cancelRequest" {
			s.handleCancelNotification(ctx, msg.Params)
			return readNext
		}

		if msg.Method == "exit" {
			s.exitReceived.Store(true)
			activeCancel()
			serveCancel()
			return readExit
		}

		if isDocumentSyncNotification(msg.Method) {
			uri, didChange := parseDidChangeNotification(msg)
			if res := cmdQueue.PushSync(queuedMessage{msg: msg, kind: kind, uri: uri, didChange: didChange}); res == queueFull {
				// Incremental offsets depend on every preceding edit. LSP has
				// no server request for a fresh copy of all affected documents.
				// Stop reading before another delta can target the wrong text.
				s.logger.ErrorContext(ctx, errSyncOverflow.Error(),
					slog.String("method", msg.Method), slog.String("uri", syncOverflowURI(msg, uri)),
					slog.Int("limit", cmdQueue.maxSyncLen))
				activeCancel()
				serveCancel()
				return readSyncOverflow
			}
			return readNext
		}

		if res := cmdQueue.Push(queuedMessage{msg: msg, kind: kind}); res == queueFull {
			s.logger.WarnContext(
				ctx,
				"dropping inbound notification: command queue full",
				slog.String("method", msg.Method),
				slog.Int("limit", cmdQueue.maxLen),
			)
		}
		return readNext

	case MessageKindRequest:
		s.enqueueRequest(ctx, tr, cmdQueue, msg, kind)
		return readNext

	case MessageKindInvalid:
		return readNext
	}

	return readNext
}

func (s *Server) enqueueRequest(
	ctx context.Context,
	tr *Transport,
	cmdQueue *commandQueue,
	msg RPCMessage,
	kind MessageKind,
) {
	idKey, _ := ClassifyAndNormalizeID(msg.ID)
	reqCtx, reqCancel := context.WithCancelCause(ctx)
	s.registerInflight(idKey, reqCancel)

	res := cmdQueue.Push(queuedMessage{
		msg:       msg,
		kind:      kind,
		idKey:     idKey,
		reqCtx:    reqCtx,
		reqCancel: reqCancel,
	})
	if res == queuePushed {
		return
	}

	s.unregisterInflight(idKey)
	reqCancel(nil)

	if res == queueFull {
		s.logger.WarnContext(
			ctx,
			"rejecting inbound request: command queue full",
			slog.String("method", msg.Method),
			slog.Int("limit", cmdQueue.maxLen),
		)
		s.sendRequestReply(ctx, tr, msg.ID, nil, &ResponseError{
			Code:    ErrCodeInternalError,
			Message: fmt.Sprintf("server command queue full (limit %d)", cmdQueue.maxLen),
		})
	}
}

func errorReplyID(raw json.RawMessage) json.RawMessage {
	_, kind := ClassifyAndNormalizeID(raw)
	if kind == IDString || kind == IDNumber {
		return raw
	}

	return json.RawMessage("null")
}

func (s *Server) registerInflight(idKey string, cancel context.CancelCauseFunc) {
	if idKey == "" {
		return
	}

	s.inflightMu.Lock()
	s.inflight[idKey] = inflightEntry{cancel: cancel}
	s.inflightMu.Unlock()
}

func (s *Server) unregisterInflight(idKey string) {
	if idKey == "" {
		return
	}

	s.inflightMu.Lock()
	delete(s.inflight, idKey)
	s.inflightMu.Unlock()
}

func (s *Server) cancelInflight(idKey string, cause error) {
	if idKey == "" {
		return
	}

	s.inflightMu.Lock()
	entry, ok := s.inflight[idKey]
	s.inflightMu.Unlock()

	if ok && entry.cancel != nil {
		entry.cancel(cause)
	}
}

func (s *Server) cancelAllInflight(cause error) {
	s.inflightMu.Lock()
	entries := make([]inflightEntry, 0, len(s.inflight))
	for _, entry := range s.inflight {
		entries = append(entries, entry)
	}
	s.inflightMu.Unlock()

	for _, entry := range entries {
		if entry.cancel != nil {
			entry.cancel(cause)
		}
	}
}

func releaseQueuedRequests(items []queuedMessage) {
	for _, item := range items {
		if item.reqCancel != nil {
			item.reqCancel(nil)
		}
		if item.done != nil {
			close(item.done)
		}
	}
}

func (s *Server) handleCancelNotification(ctx context.Context, raw json.RawMessage) {
	var params CancelParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.DebugContext(ctx, "invalid $/cancelRequest params", slog.Any("error", err))
		return
	}

	idKey, kind := ClassifyAndNormalizeID(params.ID)
	if kind != IDString && kind != IDNumber {
		return
	}

	s.cancelInflight(idKey, errCancelledByClient)
}

func (s *Server) runDispatcher(
	ctx context.Context,
	tr *Transport,
	cmdQueue *commandQueue,
	dispatchWG *sync.WaitGroup,
	workerWG *sync.WaitGroup,
	activeCancel context.CancelFunc,
) {
	defer dispatchWG.Done()

	for {
		item, ok := cmdQueue.Pop()
		if !ok {
			return
		}

		if s.handleRefreshQueueItem(ctx, tr, item) {
			continue
		}

		switch item.kind {
		case MessageKindNotification:
			s.dispatchQueuedNotification(ctx, tr, cmdQueue, item)
		case MessageKindRequest:
			s.dispatchRequestItem(ctx, tr, item, workerWG, activeCancel)
		case MessageKindInvalid, MessageKindResponse:
		}
	}
}

func (s *Server) handleRefreshQueueItem(ctx context.Context, tr *Transport, item queuedMessage) bool {
	if item.itemKind != queueItemRefresh && item.itemKind != queueItemCostRefresh {
		return false
	}

	if s.currentState() == stateInitialized {
		if item.itemKind == queueItemRefresh {
			s.refreshOpenDocDiagnostics(ctx, tr)
		} else {
			s.refreshAllOpenDocCostState(ctx, tr)
		}
	}

	if item.done != nil {
		close(item.done)
	}

	return true
}

func (s *Server) dispatchRequestItem(
	ctx context.Context,
	tr *Transport,
	item queuedMessage,
	workerWG *sync.WaitGroup,
	activeCancel context.CancelFunc,
) {
	state := s.currentState()

	if state == stateShutdown {
		s.finishSyncRequest(tr, item, nil, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: "server is shutting down",
		})
		return
	}

	if state == stateUninitialized && item.msg.Method != "initialize" {
		s.finishSyncRequest(tr, item, nil, &ResponseError{
			Code:    ErrCodeServerNotInitialized,
			Message: "server not initialized",
		})
		return
	}

	switch item.msg.Method {
	case "initialize":
		res, rpcErr := s.handleInitialize(item.reqCtx, item.msg.Params)
		s.finishSyncRequest(tr, item, res, rpcErr)

	case "shutdown":
		res, rpcErr := s.handleShutdown()
		if rpcErr == nil {
			activeCancel()
			// A worker may be awaiting workspace/applyEdit from a client
			// that is waiting for our shutdown response before sending exit.
			tr.FailPending(ErrTransportClosed)
			workerWG.Wait()
			s.stopCatalogSearchWorkers()
		}
		s.finishSyncRequest(tr, item, res, rpcErr)

	default:
		s.dispatchFeatureRequest(ctx, tr, item, workerWG)
	}
}

func (s *Server) dispatchFeatureRequest(
	ctx context.Context,
	tr *Transport,
	item queuedMessage,
	workerWG *sync.WaitGroup,
) {
	if errors.Is(context.Cause(item.reqCtx), errCancelledByClient) {
		s.unregisterInflight(item.idKey)
		item.reqCancel(nil)
		s.sendCancelledError(ctx, tr, item.msg.ID)
		return
	}

	if !s.acquireReqSlot(ctx, tr, item) {
		return
	}

	run, rpcErr := s.prepareFeatureRequest(item.reqCtx, item.msg)
	if errors.Is(context.Cause(item.reqCtx), errCancelledByClient) {
		if s.reqSem != nil {
			<-s.reqSem
		}
		s.unregisterInflight(item.idKey)
		item.reqCancel(nil)
		s.sendCancelledError(ctx, tr, item.msg.ID)
		return
	}

	if rpcErr != nil || run == nil {
		if s.reqSem != nil {
			<-s.reqSem
		}
		s.unregisterInflight(item.idKey)
		item.reqCancel(nil)
		if ctx.Err() == nil {
			s.sendRequestReply(ctx, tr, item.msg.ID, nil, rpcErr)
		}
		return
	}

	workerWG.Go(func() {
		if s.reqSem != nil {
			defer func() { <-s.reqSem }()
		}
		defer s.unregisterInflight(item.idKey)
		defer item.reqCancel(nil)

		if errors.Is(context.Cause(item.reqCtx), errCancelledByClient) {
			s.sendCancelledError(ctx, tr, item.msg.ID)
			return
		}

		res, rpcErr := run(item.reqCtx, tr)
		if errors.Is(context.Cause(item.reqCtx), errCancelledByClient) {
			s.sendCancelledError(ctx, tr, item.msg.ID)
			return
		}

		if ctx.Err() != nil {
			return
		}

		s.sendRequestReply(ctx, tr, item.msg.ID, res, rpcErr)
	})
}

func (s *Server) acquireReqSlot(ctx context.Context, tr *Transport, item queuedMessage) bool {
	if s.reqSem == nil {
		return true
	}

	select {
	case s.reqSem <- struct{}{}:
		return true
	case <-item.reqCtx.Done():
		s.unregisterInflight(item.idKey)
		item.reqCancel(nil)
		if errors.Is(context.Cause(item.reqCtx), errCancelledByClient) {
			s.sendCancelledError(ctx, tr, item.msg.ID)
		}

		return false
	case <-ctx.Done():
		s.unregisterInflight(item.idKey)
		item.reqCancel(nil)

		return false
	}
}

func (s *Server) finishSyncRequest(tr *Transport, item queuedMessage, res any, rpcErr *ResponseError) {
	defer s.unregisterInflight(item.idKey)
	defer item.reqCancel(nil)

	if errors.Is(context.Cause(item.reqCtx), errCancelledByClient) {
		s.sendCancelledError(item.reqCtx, tr, item.msg.ID)
		return
	}

	s.sendRequestReply(item.reqCtx, tr, item.msg.ID, res, rpcErr)
}

func (s *Server) sendCancelledError(ctx context.Context, tr *Transport, id json.RawMessage) {
	if err := tr.SendError(id, &ResponseError{
		Code:    ErrCodeRequestCancelled,
		Message: "request cancelled",
	}); err != nil {
		s.logger.DebugContext(ctx, "failed to send cancel response", slog.Any("error", err))
	}
}

func (s *Server) sendRequestReply(
	ctx context.Context,
	tr *Transport,
	id json.RawMessage,
	res any,
	rpcErr *ResponseError,
) {
	var err error
	if rpcErr != nil {
		err = tr.SendError(id, rpcErr)
	} else {
		err = tr.SendSuccess(id, res)
	}

	if err != nil {
		s.logger.DebugContext(ctx, "failed to send jsonrpc response", slog.Any("error", err))
	}
}

func (s *Server) currentState() serverLifecycleState {
	s.stateMu.Lock()
	st := s.lifecycle
	s.stateMu.Unlock()

	return st
}

func (s *Server) handleInitialize(ctx context.Context, raw json.RawMessage) (any, *ResponseError) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if s.lifecycle != stateUninitialized {
		return nil, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: "server already initialized",
		}
	}

	var params InitializeParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, &ResponseError{
				Code:    ErrCodeInvalidParams,
				Message: fmt.Sprintf("invalid initialize params: %v", err),
			}
		}
	}

	rootDir := extractWorkspaceRoot(params)
	clientLSP, clientLSPDef, clientWarnings, clientCfgErr := parseClientLSPOptions(params.InitializationOptions, rootDir)
	if clientCfgErr != nil {
		s.logger.WarnContext(ctx, "ignoring invalid initializationOptions", slog.Any("error", clientCfgErr))
	}
	for _, w := range clientWarnings {
		s.logger.WarnContext(ctx, "configuration", slog.String("warning", w))
	}

	clientLint, clientLintDef, clientLintErr := parseClientLintOptions(params.InitializationOptions)
	if clientLintErr != nil {
		s.logger.WarnContext(ctx, "ignoring invalid lint initializationOptions", slog.Any("error", clientLintErr))
	}

	s.docsMu.Lock()
	s.rootDir = rootDir
	s.clientLSP = clientLSP
	s.clientLSPDefined = clientLSPDef
	s.clientLint = clientLint
	s.clientLintDefined = clientLintDef
	s.docsMu.Unlock()

	refreshSupport := params.Capabilities.Workspace != nil &&
		params.Capabilities.Workspace.SemanticTokens != nil &&
		params.Capabilities.Workspace.SemanticTokens.RefreshSupport
	s.refreshSupport.Store(refreshSupport)

	codeLensRefreshSupport := params.Capabilities.Workspace != nil &&
		params.Capabilities.Workspace.CodeLens != nil &&
		params.Capabilities.Workspace.CodeLens.RefreshSupport
	s.codeLensRefreshSupport.Store(codeLensRefreshSupport)

	if ws := params.Capabilities.Workspace; ws != nil && ws.DidChangeWatchedFiles != nil {
		s.watchSupport.Store(ws.DidChangeWatchedFiles.DynamicRegistration)
		s.relativeWatchSupport.Store(ws.DidChangeWatchedFiles.RelativePatternSupport)
	}

	labelOffsetSupport := params.Capabilities.TextDocument != nil &&
		params.Capabilities.TextDocument.SignatureHelp != nil &&
		params.Capabilities.TextDocument.SignatureHelp.SignatureInformation != nil &&
		params.Capabilities.TextDocument.SignatureHelp.SignatureInformation.ParameterInformation != nil &&
		params.Capabilities.TextDocument.SignatureHelp.SignatureInformation.ParameterInformation.LabelOffsetSupport
	s.sigLabelOffsetSupport.Store(labelOffsetSupport)

	features := negotiateClientFeatures(params.Capabilities)
	s.clientFeatures.Store(&features)

	s.lifecycle = stateInitialized
	s.logger.InfoContext(ctx, "LSP server initialized", slog.String("rootDir", rootDir))

	return InitializeResult{
		Capabilities: ServerCapabilities{
			TextDocumentSync: &TextDocumentSyncOptions{
				OpenClose: true,
				Change:    TextDocumentSyncIncremental,
				Save:      &SaveOptions{IncludeText: false},
			},
			HoverProvider:            true,
			InlineCompletionProvider: true,
			CompletionProvider: &CompletionOptions{
				TriggerCharacters: []string{".", "|", "{", "%", "@", "`"},
			},
			SignatureHelpProvider: &SignatureHelpOptions{
				TriggerCharacters:   []string{"(", ","},
				RetriggerCharacters: []string{",", " "},
			},
			DefinitionProvider:         true,
			DocumentSymbolProvider:     true,
			CodeActionProvider:         codeActionProvider(features),
			CodeLensProvider:           &CodeLensOptions{ResolveProvider: false},
			DocumentFormattingProvider: true,
			ExecuteCommandProvider: &ExecuteCommandOptions{
				Commands: []string{CommandApplyFixAll, CommandExplainRule, CommandRefreshTable, CommandRefreshCatalog},
			},
			SemanticTokensProvider: &SemanticTokensOptions{
				Legend: fromAnalysisSemanticLegend(analysis.DefaultSemanticTokensLegend()),
				Range:  true,
				Full:   &SemanticTokensFullOptions{Delta: true},
			},
			Experimental: &ExperimentalCapabilities{
				BQPLSStatements:     true,
				BQPLSDocumentTables: true,
				BQPLSCatalogSearch:  true,
			},
		},
		ServerInfo: &ServerInfo{
			Name:    serverName,
			Version: s.opts.Version,
		},
	}, nil
}

func extractWorkspaceRoot(params InitializeParams) string {
	for _, folder := range params.WorkspaceFolders {
		if p, ok := uriToPath(folder.URI); ok {
			return p
		}
	}

	if p, ok := uriToPath(params.RootURI); ok {
		return p
	}

	if params.RootPath != "" {
		return filepath.Clean(params.RootPath)
	}

	return ""
}

func (s *Server) handleShutdown() (any, *ResponseError) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if s.lifecycle == stateShutdown {
		return nil, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: "server already shut down",
		}
	}

	s.lifecycle = stateShutdown
	s.shutdownReceived.Store(true)

	return nil, nil
}

func (s *Server) dispatchNotification(ctx context.Context, tr *Transport, msg RPCMessage) {
	state := s.currentState()
	if state != stateInitialized {
		return
	}

	switch msg.Method {
	case "initialized":
		s.registerConfigWatchers(ctx, tr)
	case "$/setTrace":
		return
	case "textDocument/didOpen":
		s.handleDidOpen(ctx, tr, msg.Params)
	case "textDocument/didChange":
		s.handleDidChange(ctx, tr, msg.Params)
	case "textDocument/didSave":
		s.handleDidSave(ctx, tr, msg.Params)
	case "textDocument/didClose":
		s.handleDidClose(ctx, tr, msg.Params)
	case "workspace/didChangeConfiguration":
		s.handleDidChangeConfiguration(ctx, tr, msg.Params)
	case "workspace/didChangeWatchedFiles":
		s.handleDidChangeWatchedFiles(ctx, tr, msg.Params)
	case reloadConfigMethod:
		s.reloadAllOpenDocs(ctx, tr)
	default:
		if !strings.HasPrefix(msg.Method, "$/") {
			s.logger.DebugContext(ctx, "ignoring unknown notification", slog.String("method", msg.Method))
		}
	}
}

func (s *Server) prepareFeatureRequest(
	ctx context.Context,
	msg RPCMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	switch msg.Method {
	case "textDocument/codeAction":
		return s.prepareCodeAction(msg.Params)
	case "codeAction/resolve":
		return s.prepareCodeActionResolve(msg.Params)
	case "workspace/executeCommand":
		return s.prepareExecuteCommand(msg.Params)
	case "textDocument/semanticTokens/full":
		return s.prepareSemanticTokensFull(msg.Params)
	case "textDocument/semanticTokens/full/delta":
		return s.prepareSemanticTokensDelta(msg.Params)
	case "textDocument/semanticTokens/range":
		return s.prepareSemanticTokensRange(msg.Params)
	case "textDocument/hover":
		return s.prepareHover(msg.Params)
	case "textDocument/signatureHelp":
		return s.prepareSignatureHelp(msg.Params)
	case "textDocument/inlineCompletion":
		return s.prepareInlineCompletion(msg.Params)
	case "textDocument/completion":
		return s.prepareCompletion(msg.Params)
	case "textDocument/definition":
		return s.prepareDefinition(msg.Params)
	case "textDocument/documentSymbol":
		return s.prepareDocumentSymbol(msg.Params)
	case "textDocument/codeLens":
		return s.prepareCodeLens(msg.Params)
	case "bqpls/refreshCost":
		return s.prepareRefreshCost(msg.Params)
	case "bqpls/statements":
		return s.prepareStatements(msg.Params)
	case "bqpls/documentTables":
		return s.prepareDocumentTables(msg.Params)
	case "textDocument/formatting":
		return s.prepareFormatting(ctx, msg.Params)
	default:
		return nil, &ResponseError{
			Code:    ErrCodeMethodNotFound,
			Message: "method not found: " + msg.Method,
		}
	}
}

func (s *Server) handleDidOpen(ctx context.Context, tr *Transport, raw json.RawMessage) {
	var params DidOpenTextDocumentParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.WarnContext(ctx, "invalid didOpen params", slog.Any("error", err))
		return
	}

	uri := params.TextDocument.URI
	if !s.openDocument(ctx, tr, uri, params.TextDocument.Text, params.TextDocument.Version) {
		return
	}

	if s.publishDocDiagnostics(ctx, tr, uri) {
		s.scheduleSemanticRecheck(uri, false)
	}
	s.scheduleDryRun(uri, true)
	s.publishDocCost(ctx, tr, uri)
}

// openDocument opens uri in the engine with text at version and records its
// state. When the engine rejects the text, it drops the document and
// returns false.
func (s *Server) openDocument(ctx context.Context, tr *Transport, uri, text string, version int) bool {
	loaded, docCfg := s.resolveDocConfig(ctx, uri)
	storeKey := storeCacheKey(loaded.LSP)
	cKey := costConfigKey(loaded.LSP)

	if err := s.engine.OpenDocument(uri, text, version, docCfg); err != nil {
		s.dropDocument(ctx, tr, uri, version, err)
		return false
	}

	gen, _ := s.engine.DocumentContentGen(uri)
	s.cancelSemanticRecheckTimer(uri)
	s.docsMu.Lock()
	delete(s.desynced, uri)
	s.docs[uri] = &openDocState{
		uri:                         uri,
		version:                     version,
		contentGen:                  gen,
		diagnosticsEnabled:          loaded.LSP.DiagnosticsEnabled,
		semanticRecheckAfterSeconds: loaded.LSP.SemanticRecheckAfterSeconds,
		costStatusBarEnabled:        docCostStatusEnabled(loaded.LSP),
		costDryRunDebounceMs:        loaded.LSP.CostDryRunDebounceMs,
		storeKey:                    storeKey,
		costKey:                     cKey,
		store:                       docCfg.Store,
	}
	s.docsMu.Unlock()

	return true
}

func (s *Server) handleDidChange(ctx context.Context, tr *Transport, raw json.RawMessage) {
	var params DidChangeTextDocumentParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.WarnContext(ctx, "invalid didChange params", slog.Any("error", err))
		return
	}

	s.handleDidChangeParams(ctx, tr, &params)
}

func (s *Server) handleDidChangeParams(ctx context.Context, tr *Transport, params *DidChangeTextDocumentParams) {
	uri := params.TextDocument.URI
	if !s.applyDidChange(ctx, tr, params, false) {
		return
	}

	if s.publishDocDiagnostics(ctx, tr, uri) {
		s.scheduleSemanticRecheck(uri, false)
	}
	s.publishDocCost(ctx, tr, uri)
	s.scheduleDryRun(uri, false)
}

// applyDidChange applies a didChange batch from its last full replacement
// on, and reports whether the document is open and in sync afterwards.
// superseded applies it without analysis, for a batch a queued one follows.
func (s *Server) applyDidChange(ctx context.Context, tr *Transport, params *DidChangeTextDocumentParams, superseded bool) bool {
	events := params.ContentChanges
	if i := lastReplacement(events); i >= 0 {
		events = events[i:]
	}

	changes := make([]syntax.TextChange, 0, len(events))
	for _, ch := range events {
		changes = append(changes, syntax.TextChange{
			Range: toSyntaxRangePtr(ch.Range),
			Text:  ch.Text,
		})
	}

	return s.syncDocument(ctx, tr, params.TextDocument.URI, params.TextDocument.Version, changes, superseded)
}

// syncDocument applies changes to uri at version and reports whether the
// document is open and in sync afterwards. A desynced document takes only a
// batch that starts with a full replacement, which reopens it. A rejected
// change drops the document.
func (s *Server) syncDocument(ctx context.Context, tr *Transport, uri string, version int, changes []syntax.TextChange, superseded bool) bool {
	s.docsMu.Lock()
	_, open := s.docs[uri]
	_, desynced := s.desynced[uri]
	if desynced {
		s.desynced[uri] = version
	}
	s.docsMu.Unlock()

	if desynced {
		// Only a full replacement gives incremental ranges a known base.
		if len(changes) == 0 || changes[0].Range != nil {
			s.logger.DebugContext(ctx, "ignoring incremental change to a desynced document", slog.String("uri", uri), slog.Int("version", version))
			return false
		}

		text, err := s.engine.ReplacementText(changes[0].Text, changes[1:])
		if err != nil {
			s.dropDocument(ctx, tr, uri, version, err)
			return false
		}

		return s.openDocument(ctx, tr, uri, text, version)
	}

	if !open {
		return false
	}

	apply := s.engine.ChangeDocument
	if superseded {
		apply = s.engine.ApplyChanges
	}
	if err := apply(uri, version, changes); err != nil {
		s.dropDocument(ctx, tr, uri, version, err)
		return false
	}

	s.cancelSemanticRecheckTimer(uri)

	gen, _ := s.engine.DocumentContentGen(uri)
	s.docsMu.Lock()
	if doc, ok := s.docs[uri]; ok {
		doc.version = version
		if gen != 0 && doc.contentGen != gen {
			doc.contentGen = gen
			doc.resetRecheckState()
		}
	}
	s.docsMu.Unlock()

	return true
}

func (s *Server) handleDidSave(ctx context.Context, tr *Transport, raw json.RawMessage) {
	var params DidSaveTextDocumentParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.WarnContext(ctx, "invalid didSave params", slog.Any("error", err))
		return
	}

	// The loader revalidates cached configuration by stat identity, so a save
	// needs no explicit invalidation.
	uri := params.TextDocument.URI
	if s.isConfigDocument(uri) {
		s.reloadAllOpenDocs(ctx, tr)
		return
	}

	synced, reopened := s.applySavedText(ctx, tr, uri, params.Text)
	// A save may follow a table the user just created, so forget the
	// tables known to be missing even when the document is not in sync.
	if store := s.storeForURI(uri); store != nil {
		store.ClearNegativeCache()
	}
	if !synced {
		return
	}

	// A reopen resolved the configuration already.
	configChanged := !reopened && s.refreshSingleOpenDocConfig(ctx, uri)
	if s.publishDocDiagnostics(ctx, tr, uri) {
		s.scheduleSemanticRecheck(uri, false)
	}
	s.scheduleDryRun(uri, true)
	s.publishDocCost(ctx, tr, uri)

	if configChanged {
		s.triggerSemanticRefresh()
	}
}

// applySavedText brings uri in line with the text of a didSave, when the
// client sent it. synced reports that the document is open and in sync
// afterwards; reopened, that the saved text restored a desynced document.
func (s *Server) applySavedText(ctx context.Context, tr *Transport, uri string, saved *string) (synced, reopened bool) {
	s.docsMu.RLock()
	doc, open := s.docs[uri]
	version := 0
	if open {
		version = doc.version
	}
	desyncedVersion, desynced := s.desynced[uri]
	s.docsMu.RUnlock()

	switch {
	case desynced:
		if saved == nil {
			return false, false
		}

		ok := s.openDocument(ctx, tr, uri, *saved, desyncedVersion)

		return ok, ok
	case !open:
		return false, false
	case saved == nil:
		return true, false
	}

	if cur, ok := s.engine.DocumentText(uri); ok && cur == *saved {
		return true, false
	}

	// Saves carry no LSP version: keep the client's, while the engine's new
	// content generation invalidates fixes computed on the old text.
	return s.syncDocument(ctx, tr, uri, version, []syntax.TextChange{{Text: *saved}}, false), false
}

func (s *Server) refreshSingleOpenDocConfig(ctx context.Context, uri string) bool {
	s.docsMu.RLock()
	doc, ok := s.docs[uri]
	prevStoreKey := ""
	prevCostKey := ""
	prevDiagEnabled := false
	prevRecheckSec := 0
	if ok {
		prevStoreKey = doc.storeKey
		prevCostKey = doc.costKey
		prevDiagEnabled = doc.diagnosticsEnabled
		prevRecheckSec = doc.semanticRecheckAfterSeconds
	}
	s.docsMu.RUnlock()

	if !ok {
		return false
	}

	loaded, docCfg := s.resolveDocConfig(ctx, uri)
	nextStoreKey := storeCacheKey(loaded.LSP)
	nextCostKey := costConfigKey(loaded.LSP)
	nextRecheckSec := loaded.LSP.SemanticRecheckAfterSeconds
	changed := nextStoreKey != prevStoreKey ||
		nextCostKey != prevCostKey ||
		loaded.LSP.DiagnosticsEnabled != prevDiagEnabled

	s.docsMu.Lock()
	if cur, exists := s.docs[uri]; exists {
		cur.storeKey = nextStoreKey
		cur.costKey = nextCostKey
		cur.store = docCfg.Store
		cur.diagnosticsEnabled = loaded.LSP.DiagnosticsEnabled
		cur.semanticRecheckAfterSeconds = nextRecheckSec
		if nextStoreKey != prevStoreKey || nextRecheckSec != prevRecheckSec {
			cur.resetRecheckState()
		}
		cur.costStatusBarEnabled = docCostStatusEnabled(loaded.LSP)
		cur.costDryRunDebounceMs = loaded.LSP.CostDryRunDebounceMs
	}
	s.docsMu.Unlock()

	if nextStoreKey != prevStoreKey || nextRecheckSec <= 0 || !loaded.LSP.DiagnosticsEnabled {
		s.cancelSemanticRecheckTimer(uri)
	}

	if err := s.engine.UpdateDocumentConfig(uri, docCfg); err != nil && !errors.Is(err, analysis.ErrDocumentNotOpen) {
		s.logger.WarnContext(ctx, "UpdateDocumentConfig failed", slog.String("uri", uri), slog.Any("error", err))
	}

	if changed {
		s.pruneUnusedOwnedStores()
	}

	return changed
}

func (s *Server) reloadAllOpenDocs(ctx context.Context, tr *Transport) {
	uris := s.snapshotOpenURIs()
	for _, uri := range uris {
		s.refreshSingleOpenDocConfig(ctx, uri)
		if s.publishDocDiagnostics(ctx, tr, uri) {
			s.scheduleSemanticRecheck(uri, false)
		}
		s.scheduleDryRun(uri, true)
		s.publishDocCost(ctx, tr, uri)
	}

	s.pruneUnusedOwnedStores()
	s.triggerSemanticRefresh()
}

func (s *Server) triggerSemanticRefresh() {
	select {
	case s.pullRefreshCh <- struct{}{}:
	default:
	}
}

// isConfigDocument reports whether uri names a file whose change can alter
// the configuration of open documents: a folder file (.bqlang/config.toml),
// the user file, or the explicit -config file.
func (s *Server) isConfigDocument(uri string) bool {
	fsPath, ok := uriToPath(uri)
	if !ok {
		return false
	}

	if bqconfig.IsFolderConfigPath(fsPath) {
		return true
	}

	absPath, err := filepath.Abs(fsPath)
	if err != nil {
		return false
	}

	for _, p := range []string{s.opts.ConfigPath, s.loader.UserConfigPath()} {
		if p == "" {
			continue
		}

		if abs, err := filepath.Abs(p); err == nil && abs == absPath {
			return true
		}
	}

	return false
}

// reloadConfigMethod is the bqpls notification that re-resolves the
// configuration of every open document, for clients that cannot watch files
// (an embedding application that just regained focus, an editor command).
const reloadConfigMethod = "bqpls/reloadConfig"

// configWatchRegistrationID identifies the file watcher registration.
const configWatchRegistrationID = "bqpls-config-watch"

// configWatchers returns the file watchers that cover every configuration
// file: folder files (.bqlang/config.toml) anywhere, plus the user file and
// the explicit -config file.
func (s *Server) configWatchers() []FileSystemWatcher {
	watchers := []FileSystemWatcher{
		{GlobPattern: "**/" + bqconfig.DirName + "/" + bqconfig.FileName},
	}

	for _, p := range []string{s.loader.UserConfigPath(), s.opts.ConfigPath} {
		if p == "" {
			continue
		}

		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}

		// These files usually lie outside the workspace, which a plain glob
		// does not reach.
		if s.relativeWatchSupport.Load() {
			watchers = append(watchers, FileSystemWatcher{GlobPattern: RelativePattern{
				BaseURI: pathToFileURI(filepath.Dir(abs)), Pattern: filepath.Base(abs),
			}})
		} else {
			watchers = append(watchers, FileSystemWatcher{GlobPattern: filepath.ToSlash(abs)})
		}
	}

	return watchers
}

// registerConfigWatchers asks the client to report configuration file
// changes made outside it (another editor, git checkout). The request runs on
// its own goroutine tracked by watchRegWG: the dispatcher must not wait for
// the client's reply, and Close/Serve teardown waits for it cleanly.
func (s *Server) registerConfigWatchers(ctx context.Context, tr *Transport) {
	if !s.watchSupport.Load() || ctx.Err() != nil {
		return
	}

	params := RegistrationParams{Registrations: []Registration{{
		ID:              configWatchRegistrationID,
		Method:          "workspace/didChangeWatchedFiles",
		RegisterOptions: DidChangeWatchedFilesRegistrationOptions{Watchers: s.configWatchers()},
	}}}

	regCtx, cancel := context.WithTimeout(ctx, semanticRefreshPeriod)

	s.watchRegMu.Lock()
	if s.watchRegClosed {
		s.watchRegMu.Unlock()
		cancel()

		return
	}
	s.watchRegCancel = append(s.watchRegCancel, cancel)
	s.watchRegWG.Add(1)
	s.watchRegMu.Unlock()

	go func() {
		defer s.watchRegWG.Done()
		defer cancel()

		if regCtx.Err() != nil || s.isClosed() {
			return
		}

		if _, err := tr.SendRequest(regCtx, "client/registerCapability", params); err != nil && ctx.Err() == nil && !s.isClosed() {
			s.logger.DebugContext(ctx, "config watcher registration failed", slog.Any("error", err))
		}
	}()
}

func (s *Server) handleDidChangeWatchedFiles(ctx context.Context, tr *Transport, raw json.RawMessage) {
	var params DidChangeWatchedFilesParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.WarnContext(ctx, "invalid workspace/didChangeWatchedFiles params", slog.Any("error", err))
		return
	}

	// The loader revalidates every cached file by stat identity, so a
	// reload sees the change; one reload covers any number of events.
	if slices.ContainsFunc(params.Changes, func(e FileEvent) bool { return s.isConfigDocument(e.URI) }) {
		s.reloadAllOpenDocs(ctx, tr)
	}
}

func (s *Server) handleDidChangeConfiguration(ctx context.Context, tr *Transport, raw json.RawMessage) {
	var params DidChangeConfigurationParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.WarnContext(ctx, "invalid workspace/didChangeConfiguration params", slog.Any("error", err))
		return
	}

	s.docsMu.RLock()
	rootDir := s.rootDir
	s.docsMu.RUnlock()

	clientLSP, clientLSPDef, clientWarnings, err := parseClientLSPOptions(params.Settings, rootDir)
	if err != nil {
		s.logger.WarnContext(ctx, "ignoring invalid workspace/didChangeConfiguration settings", slog.Any("error", err))
		return
	}
	for _, w := range clientWarnings {
		s.logger.WarnContext(ctx, "configuration", slog.String("warning", w))
	}

	clientLint, clientLintDef, err := parseClientLintOptions(params.Settings)
	if err != nil {
		s.logger.WarnContext(ctx, "ignoring invalid workspace/didChangeConfiguration lint settings", slog.Any("error", err))
		return
	}

	s.docsMu.Lock()
	s.clientLSP = clientLSP
	s.clientLSPDefined = clientLSPDef
	s.clientLint = clientLint
	s.clientLintDefined = clientLintDef
	s.docsMu.Unlock()

	s.reloadAllOpenDocs(ctx, tr)
}

func (s *Server) handleDidClose(ctx context.Context, tr *Transport, raw json.RawMessage) {
	var params DidCloseTextDocumentParams
	if err := json.Unmarshal(raw, &params); err != nil {
		s.logger.WarnContext(ctx, "invalid didClose params", slog.Any("error", err))
		return
	}

	s.dropDocument(ctx, tr, params.TextDocument.URI, 0, nil)
}

// dropDocument closes uri in the engine, forgets its state and clears its
// diagnostics and published cost. With cause nil the client closed it. With
// a cause the server rejected its text at version: it stays desynced until
// the client reopens it or sends its full text.
func (s *Server) dropDocument(ctx context.Context, tr *Transport, uri string, version int, cause error) {
	if cause != nil {
		s.logger.WarnContext(ctx, "document rejected; waiting for its full text or a reopen",
			slog.String("uri", uri), slog.Int("version", version), slog.Any("error", cause))
	}

	s.cancelDryRunTimer(uri)
	s.cancelSemanticRecheckTimer(uri)

	// costMu lets an in-flight cost publish finish before reading whether
	// the client holds a cost to clear.
	s.costMu.Lock()
	s.diagMu.Lock()
	s.docsMu.Lock()
	wasPublished := false
	if doc, exists := s.docs[uri]; exists {
		wasPublished = doc.hasPublishedCost
	}
	delete(s.docs, uri)
	_, wasDesynced := s.desynced[uri]
	if cause != nil {
		s.desynced[uri] = version
	} else {
		delete(s.desynced, uri)
	}
	s.docsMu.Unlock()
	s.costMu.Unlock()

	s.engine.CloseDocument(uri)

	// Clear while holding diagMu, so a publish that passed its check before
	// the close cannot land after the clear.
	if err := tr.SendNotification("textDocument/publishDiagnostics", PublishDiagnosticsParams{
		URI:         uri,
		Diagnostics: []Diagnostic{},
	}); err != nil {
		s.logger.DebugContext(ctx, "failed to publish empty diagnostics on close", slog.Any("error", err))
	}
	s.diagMu.Unlock()

	s.pruneUnusedOwnedStores()

	if wasPublished {
		s.publishEmptyDocCost(ctx, tr, uri)
	}

	if cause != nil && !wasDesynced {
		s.warnDesynced(ctx, tr, uri, cause)
	}
}

// warnDesynced tells the user, once per desync, that the server stopped
// analyzing uri and how to resume. Without it a client that never resends
// full text would lose diagnostics, completion and formatting silently.
func (s *Server) warnDesynced(ctx context.Context, tr *Transport, uri string, cause error) {
	name := uri
	if i := strings.LastIndexByte(name, '/'); i >= 0 && i+1 < len(name) {
		name = name[i+1:]
	}
	if unescaped, err := url.PathUnescape(name); err == nil {
		name = unescaped
	}

	msg := fmt.Sprintf("bqls stopped analyzing %s: %v. Reopen the file to resume.", name, cause)
	if errors.Is(cause, analysis.ErrDocumentTooLarge) {
		msg = fmt.Sprintf("bqls stopped analyzing %s: the file is over the %d MiB limit (%v). "+
			"Analysis resumes when you reopen the file at or under the limit.", name, analysis.MaxDocumentBytes>>20, cause)
	}
	if err := tr.SendNotification("window/showMessage", ShowMessageParams{Type: MessageTypeWarning, Message: msg}); err != nil {
		s.logger.DebugContext(ctx, "failed to show desync warning", slog.String("uri", uri), slog.Any("error", err))
	}
}

func (s *Server) publishDocDiagnostics(ctx context.Context, tr *Transport, uri string) bool {
	version, contentGen, diagEnabled, ok := s.readDocDiagState(uri)
	if !ok {
		return false
	}

	diags := []Diagnostic{}
	hasSemantic := false
	if diagEnabled {
		state, err := s.engine.LintState(ctx, uri)
		if err != nil {
			if !errors.Is(err, analysis.ErrDocumentNotOpen) && !errors.Is(err, context.Canceled) {
				s.logger.WarnContext(ctx, "diagnostics computation failed", slog.String("uri", uri), slog.Any("error", err))
			}

			return false
		}

		version = state.Version
		contentGen = state.ContentGen
		hasSemantic = hasSemanticAnalysisDiag(state.Diagnostics)
		diags = toLSPDiagnostics(state.Diagnostics, state.Version, state.ContentGen, s.features())
	}

	// Hold diagMu through the send, so a close cannot clear the document
	// between the check and the send and then see these diagnostics land
	// after its clear.
	s.diagMu.Lock()
	defer s.diagMu.Unlock()

	if !s.isDocDiagStateCurrent(uri, version, contentGen, diagEnabled) {
		return false
	}

	if !hasSemantic {
		s.cancelSemanticRecheckTimer(uri)
	}

	params := PublishDiagnosticsParams{
		URI:         uri,
		Diagnostics: diags,
	}
	if s.features().diagVersion {
		v := version
		params.Version = &v
	}

	if s.testBeforeDiagSend != nil {
		s.testBeforeDiagSend(uri)
	}

	if err := tr.SendNotification("textDocument/publishDiagnostics", params); err != nil {
		s.logger.DebugContext(ctx, "failed to publish diagnostics", slog.String("uri", uri), slog.Any("error", err))
	}

	return hasSemantic
}

func (s *Server) readDocDiagState(uri string) (version int, contentGen uint64, diagEnabled, ok bool) {
	s.docsMu.RLock()
	doc, exists := s.docs[uri]
	if exists {
		version = doc.version
		contentGen = doc.contentGen
		diagEnabled = doc.diagnosticsEnabled
	}
	s.docsMu.RUnlock()

	return version, contentGen, diagEnabled, exists
}

func (s *Server) isDocDiagStateCurrent(uri string, version int, contentGen uint64, diagEnabled bool) bool {
	s.docsMu.RLock()
	cur, ok := s.docs[uri]
	genMatch := cur != nil && (cur.contentGen == 0 || contentGen == 0 || cur.contentGen == contentGen)
	current := ok && cur.version == version && genMatch && cur.diagnosticsEnabled == diagEnabled
	s.docsMu.RUnlock()

	return current
}

func (s *Server) isDocAtVersion(uri string, version int, contentGen uint64) bool {
	s.docsMu.RLock()
	cur, ok := s.docs[uri]
	genMatch := cur != nil && (cur.contentGen == 0 || contentGen == 0 || cur.contentGen == contentGen)
	current := ok && cur.version == version && genMatch
	s.docsMu.RUnlock()

	return current
}

func (s *Server) prepareSemanticTokensFull(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[SemanticTokensParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		res, err := snap.SemanticTokensFull(ctx)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		data := res.Data
		if data == nil {
			data = []uint32{}
		}

		return SemanticTokens{
			ResultID: res.ResultID,
			Data:     data,
		}, nil
	}, nil
}

func (s *Server) prepareSemanticTokensDelta(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[SemanticTokensDeltaParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	prevID := params.PreviousResultID

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		res, err := snap.SemanticTokensFullDelta(ctx, prevID)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if res.IsDelta {
			return SemanticTokensDelta{
				ResultID: res.ResultID,
				Edits:    fromAnalysisSemanticEdits(res.Edits),
			}, nil
		}

		data := res.Data
		if data == nil {
			data = []uint32{}
		}

		return SemanticTokens{
			ResultID: res.ResultID,
			Data:     data,
		}, nil
	}, nil
}

func (s *Server) prepareSemanticTokensRange(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[SemanticTokensRangeParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	rng := toSyntaxRange(params.Range)

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		res, err := snap.SemanticTokensRange(ctx, rng)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		data := res.Data
		if data == nil {
			data = []uint32{}
		}

		return SemanticTokens{
			ResultID: res.ResultID,
			Data:     data,
		}, nil
	}, nil
}

func (s *Server) prepareHover(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[HoverParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	pos := toSyntaxPosition(params.Position)

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		h, err := snap.Hover(ctx, pos)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if h == nil {
			return nil, nil
		}

		return h, nil
	}, nil
}

func (s *Server) prepareSignatureHelp(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[SignatureHelpParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	pos := toSyntaxPosition(params.Position)
	labelOffsetSupport := s.sigLabelOffsetSupport.Load()

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		sh, err := snap.SignatureHelp(ctx, pos, labelOffsetSupport)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if sh == nil {
			return nil, nil
		}

		return sh, nil
	}, nil
}

const (
	catalogSearchNotificationMethod = "bqpls/catalogSearch"
	catalogLiveFillTimeout          = 3 * time.Second
	catalogLiveFillDelay            = 150 * time.Millisecond
	catalogLiveFillReuseWindow      = 5 * time.Second
	maxCatalogLiveFillRecent        = 64
)

func (s *Server) prepareCompletion(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[CompletionParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	pos := toSyntaxPosition(params.Position)
	uri := params.TextDocument.URI

	return func(ctx context.Context, tr *Transport) (any, *ResponseError) {
		var liveFillActive bool
		hooks := analysis.CompletionHooks{
			OnCatalogSearch: func(p analysis.CatalogSearchProgress) {
				if p.Phase == catalog.SearchPhaseDone && !liveFillActive {
					s.cancelActiveCatalogLiveFill()
				}
				s.sendCatalogSearchProgress(tr, uri, p)
			},
			ScheduleLiveFill: func(store *catalog.Store, req catalog.SearchRequest) bool {
				liveFillActive = s.scheduleCatalogLiveFill(tr, uri, store, req)

				return liveFillActive
			},
		}

		list, err := snap.CompleteWithHooks(ctx, pos, hooks)
		if !liveFillActive {
			s.cancelActiveCatalogLiveFill()
		}
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if list == nil {
			return &analysis.CompletionList{Items: []analysis.CompletionItem{}}, nil
		}

		if list.Items == nil {
			list.Items = []analysis.CompletionItem{}
		}

		return list, nil
	}, nil
}

func (s *Server) cancelActiveCatalogLiveFill() {
	s.catalogSearchMu.Lock()
	s.catalogSearchSeq++
	cancel := s.catalogSearchCancel
	s.catalogSearchCancel = nil
	s.catalogSearchKey = ""
	s.catalogSearchURI = ""
	s.catalogSearchMu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (s *Server) resetCatalogSearchReuse() {
	s.catalogSearchMu.Lock()
	s.catalogSearchDone = nil
	s.catalogSearchMu.Unlock()
}

func catalogLiveFillKey(store *catalog.Store, req catalog.SearchRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%p|%s|%d|%t|", store, strings.ToLower(strings.TrimSpace(strings.ReplaceAll(req.Query, "`", ""))), req.Limit, req.DisableShardCollapse)
	for i, k := range req.Kinds {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(string(k))
	}
	b.WriteByte('|')
	for i, p := range req.Projects {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strings.ToLower(strings.TrimSpace(p)))
	}
	b.WriteByte('|')
	for i, p := range req.PriorityProjects {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strings.ToLower(strings.TrimSpace(p)))
	}
	b.WriteByte('|')
	for i, d := range req.PriorityDatasets {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strings.ToLower(strings.TrimSpace(d.Project)))
		b.WriteByte('.')
		b.WriteString(strings.ToLower(strings.TrimSpace(d.Dataset)))
	}

	return b.String()
}

func (s *Server) recordCatalogSearchDoneLocked(key string, now time.Time) {
	if s.catalogSearchDone == nil {
		s.catalogSearchDone = make(map[string]time.Time, 8)
	}
	for k, ts := range s.catalogSearchDone {
		if now.Sub(ts) > catalogLiveFillReuseWindow {
			delete(s.catalogSearchDone, k)
		}
	}
	if _, exists := s.catalogSearchDone[key]; !exists && len(s.catalogSearchDone) >= maxCatalogLiveFillRecent {
		var (
			oldestKey string
			oldestAt  time.Time
		)
		for k, ts := range s.catalogSearchDone {
			if oldestKey == "" || ts.Before(oldestAt) {
				oldestKey = k
				oldestAt = ts
			}
		}
		if oldestKey != "" {
			delete(s.catalogSearchDone, oldestKey)
		}
	}
	s.catalogSearchDone[key] = now
}

func (s *Server) scheduleCatalogLiveFill(tr *Transport, uri string, store *catalog.Store, req catalog.SearchRequest) bool {
	if store == nil || tr == nil {
		return false
	}

	key := catalogLiveFillKey(store, req)
	now := time.Now()

	s.catalogSearchMu.Lock()
	if s.catalogSearchClosed || s.isClosed() || s.currentState() != stateInitialized {
		s.catalogSearchMu.Unlock()

		return false
	}

	// Reuse an identical live search already in flight without cancelling or
	// launching a duplicate.
	if s.catalogSearchCancel != nil && s.catalogSearchKey == key {
		s.catalogSearchURI = uri
		s.catalogSearchMu.Unlock()

		return true
	}

	// Reuse a live search for the exact same prefix that just finished.
	if completedAt, ok := s.catalogSearchDone[key]; ok {
		if now.Sub(completedAt) <= catalogLiveFillReuseWindow {
			prevCancel := s.catalogSearchCancel
			s.catalogSearchSeq++
			s.catalogSearchCancel = nil
			s.catalogSearchKey = ""
			s.catalogSearchURI = ""
			s.catalogSearchMu.Unlock()
			if prevCancel != nil {
				prevCancel()
			}

			return false
		}
		delete(s.catalogSearchDone, key)
	}

	prevCancel := s.catalogSearchCancel
	s.catalogSearchSeq++
	seq := s.catalogSearchSeq

	bgCtx, cancel := context.WithTimeout(context.Background(), catalogLiveFillTimeout)
	s.catalogSearchCancel = cancel
	s.catalogSearchKey = key
	s.catalogSearchURI = uri
	s.catalogSearchWG.Add(1)
	s.catalogSearchMu.Unlock()

	if prevCancel != nil {
		prevCancel()
	}

	go s.runCatalogLiveFillWorker(bgCtx, cancel, tr, uri, store, req, key, seq)

	return true
}

func (s *Server) runCatalogLiveFillWorker(
	bgCtx context.Context,
	cancel context.CancelFunc,
	tr *Transport,
	uri string,
	store *catalog.Store,
	req catalog.SearchRequest,
	key string,
	seq uint64,
) {
	defer s.catalogSearchWG.Done()
	defer cancel()

	timer := time.NewTimer(catalogLiveFillDelay)
	defer timer.Stop()
	select {
	case <-bgCtx.Done():
		return
	case <-timer.C:
	}

	final := store.Search(bgCtx, req, nil)

	s.catalogSearchMu.Lock()
	superseded := s.catalogSearchSeq != seq
	closed := s.catalogSearchClosed
	notifyURI := cmp.Or(s.catalogSearchURI, uri)
	if !superseded {
		s.catalogSearchCancel = nil
		s.catalogSearchKey = ""
		s.catalogSearchURI = ""
		if !closed && bgCtx.Err() == nil && final.Err == nil {
			s.recordCatalogSearchDoneLocked(key, time.Now())
		}
	}
	s.catalogSearchMu.Unlock()

	if closed || superseded || s.currentState() != stateInitialized {
		return
	}

	s.sendCatalogSearchProgress(tr, notifyURI, analysis.CatalogSearchProgress{
		Query:    req.Query,
		Phase:    catalog.SearchPhaseDone,
		Matches:  len(final.Hits),
		Coverage: final.Coverage,
		Err:      final.Err,
	})
}

func (s *Server) sendCatalogSearchProgress(tr *Transport, uri string, p analysis.CatalogSearchProgress) {
	if tr == nil || s.isClosed() || s.currentState() != stateInitialized {
		return
	}

	payload := CatalogSearchProgress{
		URI:      uri,
		Query:    p.Query,
		Phase:    p.Phase,
		Matches:  p.Matches,
		Coverage: p.Coverage,
	}
	if p.Err != nil && !errors.Is(p.Err, context.Canceled) {
		payload.Error = p.Err.Error()
	}

	if err := tr.SendNotification(catalogSearchNotificationMethod, payload); err != nil {
		s.logger.Debug("catalogSearch notification write failed", slog.String("uri", uri), slog.Any("error", err))
	}
}

func (s *Server) prepareInlineCompletion(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[InlineCompletionParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	pos := toSyntaxPosition(params.Position)

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		got, err := snap.InlineComplete(ctx, pos)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		out := InlineCompletionList{Items: make([]InlineCompletionItem, 0, len(got))}
		for _, g := range got {
			out.Items = append(out.Items, InlineCompletionItem{InsertText: g.Text})
		}

		return out, nil
	}, nil
}

func (s *Server) prepareDefinition(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[DefinitionParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	pos := toSyntaxPosition(params.Position)

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		locs, err := snap.Definition(ctx, pos)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if locs == nil {
			return []analysis.Location{}, nil
		}

		return locs, nil
	}, nil
}

func (s *Server) prepareDocumentSymbol(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[DocumentSymbolParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		syms, err := snap.DocumentSymbols(ctx)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		if syms == nil {
			return []analysis.DocumentSymbol{}, nil
		}

		return syms, nil
	}, nil
}

func (s *Server) prepareStatements(
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[StatementsParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	snap, err := s.engine.Snapshot(params.TextDocument.URI)
	if err != nil {
		return nil, mapAnalysisError(err)
	}

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		stmts, err := snap.Statements(ctx)
		if err != nil {
			return nil, mapAnalysisError(err)
		}

		out := make([]StatementInfo, 0, len(stmts))
		for _, st := range stmts {
			out = append(out, StatementInfo{
				Range: Range{
					Start: Position{Line: st.Range.Start.Line, Character: st.Range.Start.Character},
					End:   Position{Line: st.Range.End.Line, Character: st.Range.End.Character},
				},
				Kind: StatementKind(st.Kind),
				Text: st.Text,
			})
		}

		return StatementsResult{Statements: out}, nil
	}, nil
}

func (s *Server) prepareFormatting(
	ctx context.Context,
	raw json.RawMessage,
) (func(context.Context, *Transport) (any, *ResponseError), *ResponseError) {
	params, rpcErr := decodeParams[DocumentFormattingParams](raw)
	if rpcErr != nil {
		return nil, rpcErr
	}

	if err := ctx.Err(); err != nil {
		return nil, mapAnalysisError(err)
	}

	ts, ok := s.engine.TextSnapshot(params.TextDocument.URI)
	if !ok {
		return nil, mapAnalysisError(analysis.ErrDocumentNotOpen)
	}

	return func(ctx context.Context, _ *Transport) (any, *ResponseError) {
		if err := ctx.Err(); err != nil {
			return nil, mapAnalysisError(err)
		}

		printOpts := ts.PrintOptions
		if printOpts == nil {
			printOpts = formatter.DefaultPrintOptions()
		}

		if !ts.FormatIndentationDefined && params.Options.TabSize > 0 {
			if params.Options.TabSize > formatter.MaxIndentation {
				return nil, &ResponseError{
					Code:    ErrCodeInvalidParams,
					Message: fmt.Sprintf("tabSize exceeds the maximum indentation of %d", formatter.MaxIndentation),
				}
			}
			printOpts = printOpts.Clone()
			printOpts.Indentation = params.Options.TabSize
		}

		formatted, err := formatter.NewBigQueryFormatter(
			formatter.WithPrintOptions(printOpts),
		).Format(ts.Text)
		if err != nil {
			s.logger.DebugContext(ctx, "formatting skipped due to syntax or print error", slog.String("uri", ts.URI), slog.Any("error", err))
			return []TextEdit{}, nil
		}

		formatted = applyLSPFormattingOptions(ts.Text, formatted, params.Options)
		if formatted == ts.Text {
			return []TextEdit{}, nil
		}

		return []TextEdit{{
			Range:   fromSyntaxRange(ts.LineIndex.RangeAt(0, len(ts.Text))),
			NewText: formatted,
		}}, nil
	}, nil
}

func applyLSPFormattingOptions(original, formatted string, opts FormattingOptions) string {
	if formatted == "" {
		return formatted
	}

	if opts.InsertFinalNewline != nil && !*opts.InsertFinalNewline && !strings.HasSuffix(original, "\n") {
		return strings.TrimSuffix(formatted, "\n")
	}

	if opts.TrimFinalNewlines != nil && !*opts.TrimFinalNewlines && strings.HasSuffix(formatted, "\n") {
		if extra := countTrailingNewlines(original) - 1; extra > 0 {
			formatted += strings.Repeat("\n", extra)
		}
	}

	return formatted
}

// countTrailingNewlines counts the line endings at the end of s: "\r\n", "\n"
// and a lone "\r" each count once, as in syntax.NewLineIndex.
func countTrailingNewlines(s string) int {
	n := 0
	for i := len(s); i > 0; n++ {
		switch {
		case s[i-1] == '\n' && i > 1 && s[i-2] == '\r':
			i -= 2
		case s[i-1] == '\n' || s[i-1] == '\r':
			i--
		default:
			return n
		}
	}

	return n
}

func decodeParams[T any](raw json.RawMessage) (T, *ResponseError) {
	var zero T
	if len(raw) == 0 {
		return zero, &ResponseError{
			Code:    ErrCodeInvalidParams,
			Message: "missing params",
		}
	}

	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return zero, &ResponseError{
			Code:    ErrCodeInvalidParams,
			Message: fmt.Sprintf("invalid params: %v", err),
		}
	}

	return out, nil
}

func mapAnalysisError(err error) *ResponseError {
	if errors.Is(err, context.Canceled) {
		return &ResponseError{
			Code:    ErrCodeRequestCancelled,
			Message: "request cancelled",
		}
	}

	if errors.Is(err, analysis.ErrDocumentNotOpen) {
		return &ResponseError{
			Code:    ErrCodeInvalidParams,
			Message: err.Error(),
		}
	}

	return &ResponseError{
		Code:    ErrCodeInternalError,
		Message: err.Error(),
	}
}

func (s *Server) resolveDocConfig(ctx context.Context, rawURI string) (*bqconfig.LoadedConfig, *analysis.DocumentConfig) {
	rawLoaded := s.loadRawConfigForURI(ctx, rawURI)
	loaded := cloneLoadedConfig(rawLoaded)
	s.applyClientLSPFallback(loaded)
	store := s.getOrCreateStore(ctx, loaded.LSP)
	fsPath, _ := uriToPath(rawURI)
	effClientLSP, effClientLSPDef := s.effectiveClientLSP()

	s.docsMu.RLock()
	clientLint, clientLintDef := s.clientLint, s.clientLintDefined
	s.docsMu.RUnlock()

	return loaded, &analysis.DocumentConfig{
		Store:             store,
		Options:           loaded.LSP,
		PrintOptions:      loaded.PrintOptions,
		FilePath:          fsPath,
		LoadedConfig:      rawLoaded,
		ClientLSP:         effClientLSP,
		ClientLSPDefined:  effClientLSPDef,
		ClientLint:        clientLint,
		ClientLintDefined: clientLintDef,
	}
}

// logConfigWarnings logs each configuration warning once per server.
func (s *Server) logConfigWarnings(ctx context.Context, warnings []string) {
	if len(warnings) == 0 {
		return
	}

	s.warnedMu.Lock()
	defer s.warnedMu.Unlock()

	if s.warned == nil {
		s.warned = map[string]bool{}
	}

	for _, w := range warnings {
		if s.warned[w] {
			continue
		}

		if len(s.warned) >= maxWarnedEntries {
			clear(s.warned)
		}

		s.warned[w] = true
		s.logger.WarnContext(ctx, "configuration", slog.String("warning", w))
	}
}

func (s *Server) loadRawConfigForURI(ctx context.Context, rawURI string) *bqconfig.LoadedConfig {
	fsPath, isFile := uriToPath(rawURI)
	if isFile {
		loaded, err := s.loader.ConfigFor(fsPath, false)
		if err == nil && loaded != nil {
			s.logConfigWarnings(ctx, loaded.Warnings)

			return s.normalizeLoadedConfig(loaded)
		}

		s.logger.WarnContext(ctx, "failed to load config for URI; using defaults", slog.String("uri", rawURI), slog.Any("error", err))
		return s.defaultLoadedConfig()
	}

	s.docsMu.RLock()
	rootDir := s.rootDir
	s.docsMu.RUnlock()

	if rootDir != "" {
		loaded, err := s.loader.ConfigFor(filepath.Join(rootDir, "untitled.sql"), false)
		if err == nil && loaded != nil {
			s.logConfigWarnings(ctx, loaded.Warnings)

			return s.normalizeLoadedConfig(loaded)
		}
	}

	if s.opts.ConfigPath == "" && (s.defaultLSPOptions != nil || s.opts.Store != nil) {
		if loaded, err := s.loader.UserConfig(); err == nil && loaded != nil {
			s.logConfigWarnings(ctx, loaded.Warnings)

			return s.normalizeLoadedConfig(loaded)
		} else if err != nil {
			s.logger.WarnContext(ctx, "failed to load user config; using defaults", slog.String("uri", rawURI), slog.Any("error", err))
		}

		return s.defaultLoadedConfig()
	}

	loaded, err := s.loader.ConfigFor("", true)
	if err == nil && loaded != nil {
		return s.normalizeLoadedConfig(loaded)
	}

	if err != nil {
		s.logger.WarnContext(ctx, "failed to load fallback config; using defaults", slog.String("uri", rawURI), slog.Any("error", err))
	}

	return s.defaultLoadedConfig()
}

func (s *Server) applyServerDefaultLSPFallback(loaded *bqconfig.LoadedConfig) {
	if loaded == nil {
		return
	}

	if loaded.LSP == nil || (loaded.ConfigPath == "" && !loaded.LSPDefined.Any()) {
		loaded.LSP = s.baseLSPOptions()
	} else if s.defaultLSPOptions != nil {
		loaded.LSP = bqconfig.MergeLSPOptionsOver(s.baseLSPOptions(), loaded.LSP, loaded.LSPDefined, nil, bqconfig.LSPDefinedFields{})
	}
}

func (s *Server) applyClientLSPFallback(loaded *bqconfig.LoadedConfig) {
	if loaded == nil {
		return
	}

	s.applyServerDefaultLSPFallback(loaded)

	s.docsMu.RLock()
	clientLSP := s.clientLSP
	clientDef := s.clientLSPDefined
	s.docsMu.RUnlock()

	if clientLSP == nil || !clientDef.Any() {
		return
	}

	loaded.LSP = bqconfig.MergeLSPOptionsOver(s.baseLSPOptions(), loaded.LSP, loaded.LSPDefined, clientLSP, clientDef)
}

func (s *Server) effectiveClientLSP() (*bqconfig.LSPOptions, bqconfig.LSPDefinedFields) {
	s.docsMu.RLock()
	clientLSP := s.clientLSP
	clientDef := s.clientLSPDefined
	s.docsMu.RUnlock()

	if s.defaultLSPOptions == nil {
		if clientLSP == nil {
			return nil, bqconfig.LSPDefinedFields{}
		}

		return bqconfig.CloneOrDefaultLSPOptions(clientLSP), clientDef
	}

	effLSP := bqconfig.MergeLSPOptionsOver(s.defaultLSPOptions, clientLSP, clientDef, nil, bqconfig.LSPDefinedFields{})
	effDef := clientDef
	if s.defaultLSPOptions.RequirePartitionFilterSeverity.IsValid() {
		effDef.RequirePartitionFilterSeverity = true
	}
	if s.defaultLSPOptions.MissingPartitionFilterSeverity.IsValid() {
		effDef.MissingPartitionFilterSeverity = true
	}
	if s.defaultLSPOptions.ClusteringFilterSeverity.IsValid() {
		effDef.ClusteringFilterSeverity = true
	}

	return effLSP, effDef
}

func cloneLoadedConfig(cfg *bqconfig.LoadedConfig) *bqconfig.LoadedConfig {
	return cfg.Clone()
}

func (s *Server) normalizeLoadedConfig(cfg *bqconfig.LoadedConfig) *bqconfig.LoadedConfig {
	if cfg.PrintOptions == nil {
		cfg.PrintOptions = formatter.DefaultPrintOptions()
	}

	// Preserve loader-composed cfg.LSP and cfg.Lint pointers whenever they are
	// non-nil so cfg.RuleSourceKey() stays intact for linter.ruleTableCache.
	if cfg.LSP == nil {
		cfg.LSP = s.baseLSPOptions()
	}

	if cfg.Lint == nil {
		cfg.Lint = bqconfig.DefaultLintOptions()
	}

	return cfg
}

func (s *Server) defaultLoadedConfig() *bqconfig.LoadedConfig {
	return &bqconfig.LoadedConfig{
		PrintOptions: formatter.DefaultPrintOptions(),
		LSP:          s.baseLSPOptions(),
		Lint:         bqconfig.DefaultLintOptions(),
	}
}

func (s *Server) getOrCreateStore(ctx context.Context, lspOpts *bqconfig.LSPOptions) *catalog.Store {
	if lspOpts == nil {
		return s.defaultStore
	}

	key := storeCacheKey(lspOpts)

	s.storesMu.Lock()
	if st, ok := s.stores[key]; ok {
		s.storesMu.Unlock()

		return st
	}

	if s.storesClosed {
		s.storesMu.Unlock()

		return s.defaultStore
	}

	if call, pending := s.storeCreating[key]; pending {
		s.storesMu.Unlock()
		select {
		case <-call.done:
			return call.store
		case <-ctx.Done():
			return s.defaultStore
		}
	}

	if s.storeCreating == nil {
		s.storeCreating = make(map[string]*storeCreateCall)
	}

	call := &storeCreateCall{done: make(chan struct{})}
	s.storeCreating[key] = call
	s.storesMu.Unlock()

	st := s.createStoreUnlocked(ctx, key, lspOpts)

	s.storesMu.Lock()
	call.store = st
	delete(s.storeCreating, key)
	close(call.done)
	s.storesMu.Unlock()

	return st
}

func (s *Server) createStoreUnlocked(ctx context.Context, key string, lspOpts *bqconfig.LSPOptions) *catalog.Store {
	storeOpts := s.buildStoreOptions()
	st, err := catalog.NewStore(lspOpts, storeOpts...)
	if err != nil {
		s.logger.WarnContext(ctx, "failed to create catalog store for document; using default store", slog.Any("error", err))

		return s.defaultStore
	}

	s.storesMu.Lock()
	if s.storesClosed {
		s.storesMu.Unlock()
		_ = st.Close()

		return s.defaultStore
	}

	if existing, ok := s.stores[key]; ok {
		s.storesMu.Unlock()
		_ = st.Close()

		return existing
	}

	s.stores[key] = st
	s.ownedStores = append(s.ownedStores, st)
	s.subscribeStoreLocked(st)
	s.storesMu.Unlock()

	return st
}

// pruneUnusedOwnedStores unsubscribes and closes server-owned catalog stores
// that are no longer referenced by any open document (never touching the
// default or injected Store).
func (s *Server) pruneUnusedOwnedStores() {
	inUse := make(map[*catalog.Store]struct{})
	if s.defaultStore != nil {
		inUse[s.defaultStore] = struct{}{}
	}

	s.docsMu.RLock()
	for _, doc := range s.docs {
		if doc.store != nil {
			inUse[doc.store] = struct{}{}
		}
	}
	s.docsMu.RUnlock()

	s.storesMu.Lock()
	if s.storesClosed || len(s.ownedStores) == 0 {
		s.storesMu.Unlock()

		return
	}

	var (
		keptStores []*catalog.Store
		evicted    []*catalog.Store
		unsubs     []func()
	)
	for _, st := range s.ownedStores {
		if _, active := inUse[st]; active {
			keptStores = append(keptStores, st)
			continue
		}

		evicted = append(evicted, st)
		if list, ok := s.storeUnsubs[st]; ok {
			unsubs = append(unsubs, list...)
			delete(s.storeUnsubs, st)
		}
	}

	if len(evicted) == 0 {
		s.storesMu.Unlock()

		return
	}

	s.ownedStores = keptStores
	evictedSet := make(map[*catalog.Store]struct{}, len(evicted))
	for _, st := range evicted {
		evictedSet[st] = struct{}{}
	}
	for k, st := range s.stores {
		if _, gone := evictedSet[st]; gone {
			delete(s.stores, k)
		}
	}
	s.storesMu.Unlock()

	for _, unsub := range unsubs {
		if unsub != nil {
			unsub()
		}
	}

	for _, st := range evicted {
		_ = st.Close()
	}
}

func toSyntaxPosition(p Position) syntax.Position {
	return syntax.Position{Line: p.Line, Character: p.Character}
}

func toSyntaxRange(r Range) syntax.Range {
	return syntax.Range{
		Start: toSyntaxPosition(r.Start),
		End:   toSyntaxPosition(r.End),
	}
}

func toSyntaxRangePtr(r *Range) *syntax.Range {
	if r == nil {
		return nil
	}

	sr := toSyntaxRange(*r)

	return &sr
}

func fromSyntaxRange(r syntax.Range) Range {
	return Range{
		Start: Position{Line: r.Start.Line, Character: r.Start.Character},
		End:   Position{Line: r.End.Line, Character: r.End.Character},
	}
}

func fromAnalysisSemanticLegend(l analysis.SemanticTokensLegend) SemanticTokensLegend {
	return SemanticTokensLegend{
		TokenTypes:     slices.Clone(l.TokenTypes),
		TokenModifiers: slices.Clone(l.TokenModifiers),
	}
}

func fromAnalysisSemanticEdits(edits []analysis.SemanticTokensEdit) []SemanticTokensEdit {
	if len(edits) == 0 {
		return []SemanticTokensEdit{}
	}

	out := make([]SemanticTokensEdit, len(edits))
	for i, e := range edits {
		out[i] = SemanticTokensEdit{
			Start:       e.Start,
			DeleteCount: e.DeleteCount,
			Data:        slices.Clone(e.Data),
		}
	}

	return out
}

func (s *Server) snapshotOpenURIs() []string {
	s.docsMu.RLock()
	uris := make([]string, 0, len(s.docs))
	for uri := range s.docs {
		uris = append(uris, uri)
	}
	s.docsMu.RUnlock()

	return uris
}

func storeCacheKey(opts *bqconfig.LSPOptions) string {
	return opts.StoreCacheKey()
}

// pathToFileURI returns the file URI of an absolute path, escaped so that
// characters such as '#', '%' and spaces survive the round trip.
func pathToFileURI(p string) string {
	slash := filepath.ToSlash(p)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash // Windows drive paths: file:///C:/...
	}

	return (&url.URL{Scheme: "file", Path: slash}).String()
}

func uriToPath(rawURI string) (string, bool) {
	if rawURI == "" {
		return "", false
	}

	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}

	p := u.Path
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		p = "//" + u.Host + p
	}

	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}

	fsPath := filepath.FromSlash(p)
	if fsPath == "" {
		return "", false
	}

	return fsPath, true
}
