package lsp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

func TestCancelQueuedRequestDeterministic(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()

	// Initialize server state synchronously.
	initRes, initErr := srv.handleInitialize(t.Context(), nil)
	require.Nil(t, initErr)
	require.NotNil(t, initRes)

	inR, inW := io.Pipe()
	defer func() { _ = inW.Close() }()
	defer func() { _ = inR.Close() }()

	outR, outW := io.Pipe()
	defer func() { _ = outR.Close() }()
	defer func() { _ = outW.Close() }()

	srvTr := NewTransport(inR, outW)
	cliTr := NewTransport(outR, inW)
	cmdQueue := newCommandQueue()

	// Route a request and its $/cancelRequest before runDispatcher pops the item,
	// guaranteeing deterministic cancellation before worker execution.
	srv.routeInboundMessage(t.Context(), srvTr, cmdQueue, RPCMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("702"),
		Method:  "textDocument/semanticTokens/full",
		Params:  json.RawMessage(`{"textDocument":{"uri":"file:///tmp/x.sql"}}`),
	}, MessageKindRequest, func() {}, func() {})

	srv.routeInboundMessage(t.Context(), srvTr, cmdQueue, RPCMessage{
		JSONRPC: "2.0",
		Method:  "$/cancelRequest",
		Params:  json.RawMessage(`{"id":702}`),
	}, MessageKindNotification, func() {}, func() {})

	// Also queue a cancelled sync initialize request to cover finishSyncRequest cancel branch.
	srv.routeInboundMessage(t.Context(), srvTr, cmdQueue, RPCMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage(`"sync-cancel"`),
		Method:  "initialize",
	}, MessageKindRequest, func() {}, func() {})
	srv.routeInboundMessage(t.Context(), srvTr, cmdQueue, RPCMessage{
		JSONRPC: "2.0",
		Method:  "$/cancelRequest",
		Params:  json.RawMessage(`{"id":"sync-cancel"}`),
	}, MessageKindNotification, func() {}, func() {})

	// Invalid $/cancelRequest payloads must be ignored cleanly.
	srv.handleCancelNotification(t.Context(), json.RawMessage(`{bad`))
	srv.handleCancelNotification(t.Context(), json.RawMessage(`{"id":null}`))

	cmdQueue.Close()

	var (
		dispatchWG sync.WaitGroup
		workerWG   sync.WaitGroup
	)
	dispatchWG.Add(1)
	go func() {
		srv.runDispatcher(t.Context(), srvTr, cmdQueue, &dispatchWG, &workerWG, func() {})
		workerWG.Wait()
	}()

	got := make(map[string]RPCMessage, 2)
	for range 2 {
		frame, readErr := cliTr.ReadFrame()
		require.NoError(t, readErr)

		var msg RPCMessage
		require.NoError(t, json.Unmarshal(frame, &msg))
		key, _ := ClassifyAndNormalizeID(msg.ID)
		got[key] = msg
	}
	dispatchWG.Wait()

	require.Contains(t, got, "n:702")
	require.NotNil(t, got["n:702"].Error)
	assert.Equal(t, ErrCodeRequestCancelled, got["n:702"].Error.Code)

	require.Contains(t, got, "s:sync-cancel")
	require.NotNil(t, got["s:sync-cancel"].Error)
	assert.Equal(t, ErrCodeRequestCancelled, got["s:sync-cancel"].Error.Code)
}

func TestMapAnalysisErrorResponseErrorAndFormattingCancel(t *testing.T) {
	t.Parallel()

	var nilErr *ResponseError
	assert.Empty(t, nilErr.Error())

	cancelled := mapAnalysisError(context.Canceled)
	require.NotNil(t, cancelled)
	assert.Equal(t, ErrCodeRequestCancelled, cancelled.Code)
	assert.Equal(t, "jsonrpc error -32800: request cancelled", cancelled.Error())

	notOpen := mapAnalysisError(analysis.ErrDocumentNotOpen)
	require.NotNil(t, notOpen)
	assert.Equal(t, ErrCodeInvalidParams, notOpen.Code)

	internal := mapAnalysisError(errors.New("unexpected failure"))
	require.NotNil(t, internal)
	assert.Equal(t, ErrCodeInternalError, internal.Code)
	assert.Contains(t, internal.Message, "unexpected failure")

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, rpcErr := srv.prepareFormatting(canceledCtx, json.RawMessage(`{"textDocument":{"uri":"file:///tmp/a.sql"},"options":{"tabSize":2,"insertSpaces":true}}`))
	require.NotNil(t, rpcErr)
	assert.Equal(t, ErrCodeRequestCancelled, rpcErr.Code)

	// Missing params on decodeParams -> -32602.
	_, decErr := decodeParams[HoverParams](nil)
	require.NotNil(t, decErr)
	assert.Equal(t, ErrCodeInvalidParams, decErr.Code)
}

func TestIsConfigDocumentAndLoadInitialConfigFallback(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	customCfg := filepath.Join(wsDir, "custom.toml")
	require.NoError(t, os.WriteFile(customCfg, []byte("[format]\n"), 0o600))

	srv, err := NewServer(ServerOptions{ConfigPath: customCfg})
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()

	assert.False(t, srv.isConfigDocument("untitled:foo.sql"))
	assert.True(t, srv.isConfigDocument("file://"+filepath.ToSlash(customCfg)))
	assert.False(t, srv.isConfigDocument("file://"+filepath.ToSlash(filepath.Join(wsDir, bqconfig.LegacyFileName))),
		"legacy .bqfmt.toml is not a config document")
	assert.True(t, srv.isConfigDocument("file://"+filepath.ToSlash(bqconfig.FolderConfigPath(wsDir))))
	assert.False(t, srv.isConfigDocument("file://"+filepath.ToSlash(filepath.Join(wsDir, bqconfig.FileName))),
		"config.toml outside a .bqlang folder is not configuration")
	assert.False(t, srv.isConfigDocument("file://"+filepath.ToSlash(filepath.Join(wsDir, "query.sql"))))

	userFile := filepath.Join(t.TempDir(), "bqlang", bqconfig.FileName)
	userLoader, err := bqconfig.NewLoader("", bqconfig.WithUserConfig(userFile))
	require.NoError(t, err)
	userSrv, err := NewServer(ServerOptions{Loader: userLoader})
	require.NoError(t, err)
	defer func() { _ = userSrv.Close() }()
	assert.True(t, userSrv.isConfigDocument("file://"+filepath.ToSlash(userFile)), "the user file")

	// loadInitialDefaultConfig warning fallback when loader encounters malformed .bqlang/config.toml.
	badDir := t.TempDir()
	badCfg := bqconfig.FolderConfigPath(badDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(badCfg), 0o750))
	require.NoError(t, os.WriteFile(badCfg, []byte("[format\nbad = ???"), 0o600))
	loader, lErr := bqconfig.NewLoader("")
	require.NoError(t, lErr)
	cfg := loadInitialDefaultConfig(loader, slog.New(slog.DiscardHandler))
	require.NotNil(t, cfg)
	require.NotNil(t, cfg.LSP)
}

func TestPublishDocDiagnosticsSkipsStaleVersionAndClosedDoc(t *testing.T) {
	t.Parallel()

	srv, err := NewServer(ServerOptions{})
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()

	var out bytes.Buffer
	tr := NewTransport(bytes.NewReader(nil), &out)

	uri := "file:///tmp/diag_guard.sql"
	srv.docsMu.Lock()
	srv.docs[uri] = &openDocState{
		uri:                uri,
		version:            1,
		diagnosticsEnabled: true,
	}
	srv.docsMu.Unlock()

	assert.True(t, srv.isDocDiagStateCurrent(uri, 1, 0, true))
	assert.False(t, srv.isDocDiagStateCurrent(uri, 2, 0, true))
	assert.False(t, srv.isDocDiagStateCurrent(uri, 1, 0, false))
	assert.False(t, srv.isDocDiagStateCurrent("file:///tmp/missing.sql", 1, 0, true))

	// Calling publishDocDiagnostics when engine doesn't have the doc returns silently without emitting.
	srv.publishDocDiagnostics(t.Context(), tr, uri)
	assert.Empty(t, out.Bytes())

	// Calling publishDocDiagnostics on unopened URI returns silently.
	srv.publishDocDiagnostics(t.Context(), tr, "file:///tmp/missing.sql")
	assert.Empty(t, out.Bytes())
}

func TestTransportChunkedPayloadAndClosedSendRequest(t *testing.T) {
	t.Parallel()

	payload := bytes.Repeat([]byte("a"), chunkedReadThreshold+4096)
	var wire bytes.Buffer
	writerTr := NewTransportWithLimit(bytes.NewReader(nil), &wire, 0)
	require.NoError(t, writerTr.WriteFrame(payload))

	readerTr := NewTransport(&wire, io.Discard)
	got, err := readerTr.ReadFrame()
	require.NoError(t, err)
	assert.Equal(t, payload, got)

	// SendRequest on already-closed transport returns ErrTransportClosed immediately.
	readerTr.FailPending(nil)
	_, reqErr := readerTr.SendRequest(t.Context(), "workspace/semanticTokens/refresh", nil)
	require.ErrorIs(t, reqErr, ErrTransportClosed)

	// DeliverResponse returns false for unknown / invalid IDs.
	assert.False(t, readerTr.DeliverResponse(RPCMessage{ID: json.RawMessage("null")}))
	assert.False(t, readerTr.DeliverResponse(RPCMessage{ID: json.RawMessage("9999")}))

	// Canceled SendRequest returns context error.
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	defer func() { _ = pr.Close() }()

	var sink bytes.Buffer
	tr := NewTransport(pr, &sink)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, timeoutErr := tr.SendRequest(ctx, "workspace/semanticTokens/refresh", nil)
	require.ErrorIs(t, timeoutErr, context.DeadlineExceeded)
}

func TestInjectedStoreNotBypassedByCWDConfigToml(t *testing.T) {
	cwdDir := t.TempDir()
	cwdCfg := bqconfig.FolderConfigPath(cwdDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cwdCfg), 0o750))
	require.NoError(t, os.WriteFile(
		cwdCfg,
		[]byte("[cost]\nwarn_above = \"$1\"\n"),
		0o600,
	))
	t.Chdir(cwdDir)

	prefOpts := bqconfig.DefaultLSPOptions()
	prefOpts.DefaultProject = "pref-proj"
	prefOpts.DefaultDataset = "pref-ds"
	prefOpts.CacheDir = t.TempDir()

	shared, err := catalog.NewStore(prefOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = shared.Close() })

	srv, err := NewServer(ServerOptions{
		Store:             shared,
		DefaultLSPOptions: prefOpts,
	})
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()

	// Untitled doc with empty rootDir must resolve to prefOpts and reuse the injected Store.
	loaded, docCfg := srv.resolveDocConfig(t.Context(), "untitled:scratch.sql")
	assert.Equal(t, "pref-proj", loaded.LSP.DefaultProject)
	assert.Same(t, shared, docCfg.Store)

	// File outside cwd with no .bqlang/config.toml must also reuse the injected Store.
	otherDir := t.TempDir()
	fileLoaded, fileCfg := srv.resolveDocConfig(t.Context(), "file://"+filepath.ToSlash(filepath.Join(otherDir, "q.sql")))
	assert.Equal(t, "pref-proj", fileLoaded.LSP.DefaultProject)
	assert.Same(t, shared, fileCfg.Store)

	srv.storesMu.Lock()
	assert.Empty(t, srv.ownedStores)
	srv.storesMu.Unlock()
}

func TestPruneUnusedOwnedStoresOnConfigChange(t *testing.T) {
	t.Parallel()

	prefOpts := bqconfig.DefaultLSPOptions()
	prefOpts.DefaultProject = "base-proj"
	prefOpts.CacheDir = t.TempDir()

	shared, err := catalog.NewStore(prefOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = shared.Close() })

	srv, err := NewServer(ServerOptions{
		Store:             shared,
		DefaultLSPOptions: prefOpts,
	})
	require.NoError(t, err)
	defer func() { _ = srv.Close() }()

	var out bytes.Buffer
	tr := NewTransport(bytes.NewReader(nil), &out)

	uri := "untitled:cfg_churn.sql"
	openRaw, err := json.Marshal(DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: "SELECT 1"},
	})
	require.NoError(t, err)
	srv.handleDidOpen(t.Context(), tr, openRaw)

	// Switch default_project across 5 distinct configs; obsolete server-owned stores must be pruned.
	for i := range 5 {
		cfgRaw, mErr := json.Marshal(DidChangeConfigurationParams{
			Settings: json.RawMessage(`{"default_project":"proj-` + string(rune('a'+i)) + `"}`),
		})
		require.NoError(t, mErr)
		srv.handleDidChangeConfiguration(t.Context(), tr, cfgRaw)

		srv.storesMu.Lock()
		ownedCount := len(srv.ownedStores)
		srv.storesMu.Unlock()
		assert.Equal(t, 1, ownedCount, "only the currently active override store should remain owned")
	}

	// Closing the document prunes the last override store, leaving the injected Store intact.
	closeRaw, err := json.Marshal(DidCloseTextDocumentParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	})
	require.NoError(t, err)
	srv.handleDidClose(t.Context(), tr, closeRaw)

	srv.storesMu.Lock()
	assert.Empty(t, srv.ownedStores)
	assert.Contains(t, srv.storeUnsubs, shared)
	srv.storesMu.Unlock()
}

func TestServerUsesInjectedLoader(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfgPath := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	require.NoError(t, os.WriteFile(cfgPath, []byte("[cost]\nwarn_above = \"$3\"\n"), 0o600))

	loader, err := bqconfig.NewLoader("", bqconfig.WithUserConfig(""))
	require.NoError(t, err)

	srv, err := NewServer(ServerOptions{Loader: loader})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	assert.Same(t, loader, srv.loader)

	loaded := srv.loadRawConfigForURI(t.Context(), "file://"+filepath.ToSlash(filepath.Join(dir, "q.sql")))
	assert.InDelta(t, 3.0, loaded.LSP.CostWarningThresholdUSD, 0)

	// An edit is visible without didSave invalidation.
	require.NoError(t, os.WriteFile(cfgPath, []byte("[cost]\nwarn_above = \"$7\"\n"), 0o600))

	loaded = srv.loadRawConfigForURI(t.Context(), "file://"+filepath.ToSlash(filepath.Join(dir, "q.sql")))
	assert.InDelta(t, 7.0, loaded.LSP.CostWarningThresholdUSD, 0)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func staticTokenProvider(context.Context) (string, error) {
	return "test-token", nil
}

func newSnapshotTestServer(t *testing.T, initCaps ClientCapabilities, debounceMs int) (*Server, string, *Transport) {
	t.Helper()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))

	tableJSON := `{
		"tableReference": {"projectId": "my-proj", "datasetId": "analytics", "tableId": "events"},
		"type": "TABLE",
		"description": "User event log",
		"numBytes": "1048576",
		"numRows": "100",
		"schema": {
			"fields": [
				{"name": "event_date", "type": "DATE", "mode": "REQUIRED"},
				{"name": "tenant_id", "type": "STRING", "mode": "REQUIRED"},
				{"name": "payload", "type": "STRING", "mode": "NULLABLE"}
			]
		},
		"timePartitioning": {"type": "DAY", "field": "event_date", "requirePartitionFilter": true},
		"clustering": {"fields": ["tenant_id"]}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "my-proj.analytics.events.json"), []byte(tableJSON), 0o600))

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"
	opts.SchemaDirs = []string{schemaDir}
	opts.CacheDir = filepath.Join(wsDir, ".cache")
	opts.BigQueryAPIEnabled = false
	opts.DiagnosticsEnabled = true
	opts.CostEstimationEnabled = true
	opts.CostCodeLensEnabled = true
	opts.CostStatusBarEnabled = true
	opts.CostDryRunDebounceMs = debounceMs

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	srv, err := NewServer(ServerOptions{
		Logger:            slog.New(slog.DiscardHandler),
		Store:             store,
		DefaultLSPOptions: opts,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = srv.Close() })

	initRaw, err := json.Marshal(InitializeParams{
		RootURI:      pathToFileURI(wsDir),
		Capabilities: initCaps,
	})
	require.NoError(t, err)

	_, initErr := srv.handleInitialize(t.Context(), initRaw)
	require.Nil(t, initErr)

	var out lockedBuffer
	tr := NewTransport(bytes.NewReader(nil), &out)

	return srv, wsDir, tr
}

func mustMarshalParams(t *testing.T, v any) json.RawMessage {
	t.Helper()

	raw, err := json.Marshal(v)
	require.NoError(t, err)

	return raw
}

func openDocSync(t *testing.T, srv *Server, tr *Transport, uri, text string) {
	t.Helper()

	srv.handleDidOpen(t.Context(), tr, mustMarshalParams(t, DidOpenTextDocumentParams{
		TextDocument: TextDocumentItem{
			URI:        uri,
			LanguageID: "bqlang",
			Version:    1,
			Text:       text,
		},
	}))
}

func changeDocSync(t *testing.T, srv *Server, tr *Transport, uri string, version int, text string) {
	t.Helper()

	srv.handleDidChange(t.Context(), tr, mustMarshalParams(t, DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: version},
		ContentChanges: []TextDocumentContentChangeEvent{{Text: text}},
	}))
}

func closeDocSync(t *testing.T, srv *Server, tr *Transport, uri string) {
	t.Helper()

	srv.handleDidClose(t.Context(), tr, mustMarshalParams(t, DidCloseTextDocumentParams{
		TextDocument: TextDocumentIdentifier{URI: uri},
	}))
}

// mutateAfterPrepare deterministically mutates or closes uri in s.engine after
// prepareFeatureRequest and asserts the mutation has already taken effect
// before the worker closure runs.
func mutateAfterPrepare(t *testing.T, srv *Server, tr *Transport, uri, mode string, nextVer int, nextText string) {
	t.Helper()

	switch mode {
	case "didChange":
		changeDocSync(t, srv, tr, uri, nextVer, nextText)
		got, ok := srv.engine.DocumentText(uri)
		require.True(t, ok, "document must remain open after didChange")
		require.Equal(t, nextText, got, "engine must already hold v2 text before worker runs")
	case "didClose":
		closeDocSync(t, srv, tr, uri)
		_, ok := srv.engine.DocumentText(uri)
		require.False(t, ok, "engine must already have closed document before worker runs")
	default:
		t.Fatalf("unknown mutation mode %q", mode)
	}
}

func TestSnapshotAtDispatchAllFeaturesDeterministic(t *testing.T) {
	t.Parallel()

	modes := []string{"didChange", "didClose"}

	t.Run("semanticTokens_full_empty_v1", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "empty.sql"))
				openDocSync(t, srv, tr, uri, "")

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/semanticTokens/full",
					Params: mustMarshalParams(t, SemanticTokensParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
					}),
				})
				require.Nil(t, rpcErr)
				require.NotNil(t, run)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS second")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				tokens, ok := res.(SemanticTokens)
				require.True(t, ok)
				assert.Empty(t, tokens.Data, "v1 empty doc must return 0 tokens even after %s", mode)
				assert.NotEmpty(t, tokens.ResultID)
			})
		}
	})

	t.Run("semanticTokens_full_delta", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "delta.sql"))
				openDocSync(t, srv, tr, uri, "")

				runV1, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/semanticTokens/full",
					Params: mustMarshalParams(t, SemanticTokensParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
					}),
				})
				require.Nil(t, rpcErr)
				resV1, errV1 := runV1(t.Context(), tr)
				require.Nil(t, errV1)
				v1ID := resV1.(SemanticTokens).ResultID
				require.NotEmpty(t, v1ID)

				changeDocSync(t, srv, tr, uri, 2, "SELECT 2 AS second")
				runDelta, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/semanticTokens/full/delta",
					Params: mustMarshalParams(t, SemanticTokensDeltaParams{
						TextDocument:     TextDocumentIdentifier{URI: uri},
						PreviousResultID: v1ID,
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 3, "SELECT 3 AS third, 4 AS fourth, 5 AS fifth")

				res, err := runDelta(t.Context(), tr)
				require.Nil(t, err)
				delta, ok := res.(SemanticTokensDelta)
				require.True(t, ok, "expected delta against v1, got %T", res)
				require.Len(t, delta.Edits, 1)
				assert.Equal(t, uint32(0), delta.Edits[0].Start)
				assert.Equal(t, uint32(0), delta.Edits[0].DeleteCount)
				assert.Len(t, delta.Edits[0].Data, 20, "v2 SELECT 2 AS second has exactly 4 tokens (20 uint32s)")
			})
		}
	})

	t.Run("semanticTokens_range", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "range.sql"))
				openDocSync(t, srv, tr, uri, "SELECT 1 AS first\nSELECT 2 AS second\n")

				req := RPCMessage{
					Method: "textDocument/semanticTokens/range",
					Params: mustMarshalParams(t, SemanticTokensRangeParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Range: Range{
							Start: Position{Line: 0, Character: 0},
							End:   Position{Line: 0, Character: 17},
						},
					}),
				}
				baseRun, baseErr := srv.prepareFeatureRequest(t.Context(), req)
				require.Nil(t, baseErr)
				baseRes, baseRunErr := baseRun(t.Context(), tr)
				require.Nil(t, baseRunErr)
				wantData := baseRes.(SemanticTokens).Data
				require.Len(t, wantData, 20)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), req)
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "\n\nSELECT 99 AS shifted_down\n")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				assert.Equal(t, wantData, res.(SemanticTokens).Data)
			})
		}
	})

	t.Run("hover", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "hover.sql"))
				v1 := "SELECT event_date FROM events"
				openDocSync(t, srv, tr, uri, v1)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/hover",
					Params: mustMarshalParams(t, HoverParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Position:     Position{Line: 0, Character: strings.Index(v1, "events")},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "\n\nSELECT 2 AS second")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				h, ok := res.(*analysis.Hover)
				require.True(t, ok)
				require.NotNil(t, h)
				assert.Contains(t, h.Contents.Value, "User event log")
			})
		}
	})

	t.Run("completion", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "comp.sql"))
				v1 := "SELECT e. FROM events AS e"
				openDocSync(t, srv, tr, uri, v1)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/completion",
					Params: mustMarshalParams(t, CompletionParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Position:     Position{Line: 0, Character: len("SELECT e.")},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS second")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				list, ok := res.(*analysis.CompletionList)
				require.True(t, ok)
				labels := make([]string, 0, len(list.Items))
				for _, item := range list.Items {
					labels = append(labels, item.Label)
				}
				assert.Contains(t, labels, "event_date")
				assert.Contains(t, labels, "tenant_id")
			})
		}
	})

	t.Run("signatureHelp", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "sig.sql"))
				v1 := "SELECT DATE_TRUNC(event_date, DAY) FROM events"
				openDocSync(t, srv, tr, uri, v1)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/signatureHelp",
					Params: mustMarshalParams(t, SignatureHelpParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Position:     Position{Line: 0, Character: strings.Index(v1, "DAY")},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS second")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				sh, ok := res.(*analysis.SignatureHelp)
				require.True(t, ok)
				require.NotNil(t, sh)
				require.NotEmpty(t, sh.Signatures)
				assert.Contains(t, sh.Signatures[*sh.ActiveSignature].Label, "DATE_TRUNC(")
				assert.Equal(t, 1, *sh.ActiveParameter)
			})
		}
	})

	t.Run("inlineCompletion", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "inline.sql"))
				v1 := "SELECT event_date\n  FROM events \n"
				openDocSync(t, srv, tr, uri, v1)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/inlineCompletion",
					Params: mustMarshalParams(t, InlineCompletionParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Position:     Position{Line: 1, Character: len("  FROM events ")},
						Context:      InlineCompletionContext{TriggerKind: 2},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS second\n")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				out, ok := res.(InlineCompletionList)
				require.True(t, ok)
				require.NotEmpty(t, out.Items)
				assert.Equal(t, "WHERE event_date = CURRENT_DATE()", out.Items[0].InsertText)
			})
		}
	})

	t.Run("definition", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "def.sql"))
				v1 := "WITH v1_cte AS (SELECT 1 AS x)\nSELECT x FROM v1_cte"
				openDocSync(t, srv, tr, uri, v1)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/definition",
					Params: mustMarshalParams(t, DefinitionParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Position:     Position{Line: 1, Character: len("SELECT x FROM ")},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "\n\nWITH v2_cte AS (SELECT 2 AS y)\nSELECT y FROM v2_cte")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				locs, ok := res.([]analysis.Location)
				require.True(t, ok)
				require.Len(t, locs, 1)
				assert.Equal(t, 0, locs[0].Range.Start.Line)
			})
		}
	})

	t.Run("documentSymbol", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "sym.sql"))
				openDocSync(t, srv, tr, uri, "WITH v1_cte AS (SELECT 1 AS x) SELECT x FROM v1_cte")

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/documentSymbol",
					Params: mustMarshalParams(t, DocumentSymbolParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "WITH v2_cte AS (SELECT 2 AS y) SELECT y FROM v2_cte")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				syms, ok := res.([]analysis.DocumentSymbol)
				require.True(t, ok)
				raw, mErr := json.Marshal(syms)
				require.NoError(t, mErr)
				assert.Contains(t, string(raw), "v1_cte")
				assert.NotContains(t, string(raw), "v2_cte")
			})
		}
	})

	t.Run("codeLens", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "lens.sql"))
				openDocSync(t, srv, tr, uri, "SELECT event_date FROM events")

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/codeLens",
					Params: mustMarshalParams(t, CodeLensParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 1;\nSELECT 2;\nSELECT 3;")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				lenses, ok := res.([]analysis.CodeLens)
				require.True(t, ok)
				require.Len(t, lenses, 1)
				assert.Equal(t, 0, lenses[0].Range.Start.Line)
			})
		}
	})

	t.Run("codeAction_and_resolve", func(t *testing.T) {
		t.Parallel()

		caps := ClientCapabilities{
			Workspace: &WorkspaceClientCapabilities{
				ApplyEdit:     true,
				WorkspaceEdit: &WorkspaceEditClientCapabilities{DocumentChanges: true},
			},
			TextDocument: &TextDocumentClientCapabilities{
				CodeAction: &CodeActionClientCapabilities{
					CodeActionLiteralSupport: &CodeActionLiteralSupport{},
				},
			},
		}

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, caps, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "ca.sql"))
				openDocSync(t, srv, tr, uri, "SELECT COUNT(1) AS n FROM events\n")

				lintState, lErr := srv.engine.LintState(t.Context(), uri)
				require.NoError(t, lErr)
				var rawDiags []json.RawMessage
				for _, d := range toLSPDiagnostics(lintState.Diagnostics, lintState.Version, lintState.ContentGen, srv.features()) {
					rawDiags = append(rawDiags, mustMarshalParams(t, d))
				}
				require.NotEmpty(t, rawDiags)

				runQuickFix, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/codeAction",
					Params: mustMarshalParams(t, CodeActionParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Range:        Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 32}},
						Context: CodeActionContext{
							Diagnostics: rawDiags,
							Only:        []string{CodeActionKindQuickFix},
						},
					}),
				})
				require.Nil(t, rpcErr)

				runCA, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/codeAction",
					Params: mustMarshalParams(t, CodeActionParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Range:        Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 32}},
						Context:      CodeActionContext{Only: []string{CodeActionKindSourceFixAllBQPLS}},
					}),
				})
				require.Nil(t, rpcErr)

				runResolve, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "codeAction/resolve",
					Params: mustMarshalParams(t, CodeAction{
						Title: fixAllTitle,
						Kind:  CodeActionKindSourceFixAllBQPLS,
						Data:  encodeFixAllData(uri, 1, lintState.ContentGen),
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "\n\nSELECT 2 AS second\n")

				resQF, err := runQuickFix(t.Context(), tr)
				require.Nil(t, err)
				qfActions, ok := resQF.([]CodeAction)
				require.True(t, ok)
				require.NotEmpty(t, qfActions)
				require.NotNil(t, qfActions[0].Edit)
				require.Len(t, qfActions[0].Edit.DocumentChanges, 1)
				assert.Equal(t, 1, qfActions[0].Edit.DocumentChanges[0].TextDocument.Version)

				resCA, err := runCA(t.Context(), tr)
				require.Nil(t, err)
				actions, ok := resCA.([]CodeAction)
				require.True(t, ok)
				require.Len(t, actions, 1)
				require.NotNil(t, actions[0].Edit)
				require.Len(t, actions[0].Edit.DocumentChanges, 1)
				assert.Equal(t, 1, actions[0].Edit.DocumentChanges[0].TextDocument.Version)
				assert.Equal(t, "*", actions[0].Edit.DocumentChanges[0].Edits[0].NewText)

				resResolve, err := runResolve(t.Context(), tr)
				require.Nil(t, err)
				resolved, ok := resResolve.(CodeAction)
				require.True(t, ok)
				require.NotNil(t, resolved.Edit)
				require.Len(t, resolved.Edit.DocumentChanges, 1)
				assert.Equal(t, 1, resolved.Edit.DocumentChanges[0].TextDocument.Version)
				assert.Equal(t, "*", resolved.Edit.DocumentChanges[0].Edits[0].NewText)
			})
		}
	})

	t.Run("formatting", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "fmt.sql"))
				v1 := "select a from (select 1 as a)"
				openDocSync(t, srv, tr, uri, v1)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "textDocument/formatting",
					Params: mustMarshalParams(t, DocumentFormattingParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
						Options:      FormattingOptions{TabSize: 2, InsertSpaces: true},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "\n\nSELECT 2 AS second\n")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				edits, ok := res.([]TextEdit)
				require.True(t, ok)
				require.Len(t, edits, 1)
				assert.Equal(t, Range{
					Start: Position{Line: 0, Character: 0},
					End:   Position{Line: 0, Character: len(v1)},
				}, edits[0].Range)
				assert.Contains(t, edits[0].NewText, "SELECT")
				assert.NotContains(t, edits[0].NewText, "second")
			})
		}
	})

	t.Run("bqpls_statements", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "stmts.sql"))
				v1 := "SELECT 1 AS v1_one"
				openDocSync(t, srv, tr, uri, v1)

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "bqpls/statements",
					Params: mustMarshalParams(t, StatementsParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS v2_two; SELECT 3 AS v2_three")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				out, ok := res.(StatementsResult)
				require.True(t, ok)
				require.Len(t, out.Statements, 1)
				assert.Equal(t, v1, out.Statements[0].Text)
			})
		}
	})

	t.Run("bqpls_documentTables", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "tables.sql"))
				openDocSync(t, srv, tr, uri, "SELECT event_date FROM events")

				// Bounds check runs before snapshotting (even on unopened URIs).
				tooMany := make([]string, analysis.MaxDocumentExtraRefs+1)
				for i := range tooMany {
					tooMany[i] = "my-proj.analytics.events"
				}
				_, boundErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "bqpls/documentTables",
					Params: mustMarshalParams(t, DocumentTablesParams{
						TextDocument: TextDocumentIdentifier{URI: "untitled:not-open.sql"},
						ExtraRefs:    tooMany,
					}),
				})
				require.NotNil(t, boundErr)
				assert.Equal(t, ErrCodeInvalidParams, boundErr.Code)
				assert.Contains(t, boundErr.Message, analysis.ErrTooManyExtraRefs.Error())

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "bqpls/documentTables",
					Params: mustMarshalParams(t, DocumentTablesParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS second")

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				out, ok := res.(DocumentTablesResult)
				require.True(t, ok)
				require.Len(t, out.Tables, 1)
				assert.Equal(t, "my-proj.analytics.events", out.Tables[0].Ref)
			})
		}
	})

	t.Run("bqpls_refreshCost_preserves_v2_debounce_timer", func(t *testing.T) {
		t.Parallel()

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, ClientCapabilities{}, 60000)
				uri := pathToFileURI(filepath.Join(wsDir, "cost.sql"))
				openDocSync(t, srv, tr, uri, "SELECT event_date FROM events")

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "bqpls/refreshCost",
					Params: mustMarshalParams(t, RefreshCostParams{
						TextDocument: TextDocumentIdentifier{URI: uri},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS second")

				var v2Timer *time.Timer
				if mode == "didChange" {
					srv.dryRunTimersMu.Lock()
					v2Timer = srv.dryRunTimers[uri]
					srv.dryRunTimersMu.Unlock()
					require.NotNil(t, v2Timer, "didChange(v2) must have scheduled a debounce timer")
				}

				res, err := run(t.Context(), tr)
				require.Nil(t, err)
				summary, ok := res.(*analysis.DocumentCostSummary)
				require.True(t, ok)
				assert.Equal(t, 1, summary.Version)
				assert.Equal(t, int64(1048576), summary.TotalBytesProcessed)

				if mode == "didChange" {
					srv.dryRunTimersMu.Lock()
					afterTimer := srv.dryRunTimers[uri]
					srv.dryRunTimersMu.Unlock()
					assert.Same(t, v2Timer, afterTimer, "v1 refreshCost worker must NOT cancel v2's debounce timer")
				}
			})
		}
	})

	t.Run("applyFixAll_unversioned_guard_skips_stale_edit", func(t *testing.T) {
		t.Parallel()

		// Client supports workspace/applyEdit but NOT versioned documentChanges.
		caps := ClientCapabilities{
			Workspace: &WorkspaceClientCapabilities{
				ApplyEdit:     true,
				WorkspaceEdit: &WorkspaceEditClientCapabilities{DocumentChanges: false},
			},
		}

		for _, mode := range modes {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()

				srv, wsDir, tr := newSnapshotTestServer(t, caps, 0)
				uri := pathToFileURI(filepath.Join(wsDir, "fixall.sql"))
				openDocSync(t, srv, tr, uri, "SELECT COUNT(1) AS n FROM events\n")

				run, rpcErr := srv.prepareFeatureRequest(t.Context(), RPCMessage{
					Method: "workspace/executeCommand",
					Params: mustMarshalParams(t, ExecuteCommandParams{
						Command:   CommandApplyFixAll,
						Arguments: []json.RawMessage{mustMarshalParams(t, uri)},
					}),
				})
				require.Nil(t, rpcErr)

				mutateAfterPrepare(t, srv, tr, uri, mode, 2, "SELECT 2 AS second\n")

				var wireOut lockedBuffer
				applyTr := NewTransport(bytes.NewReader(nil), &wireOut)

				res, err := run(t.Context(), applyTr)
				require.Nil(t, err)
				out, ok := res.(ApplyWorkspaceEditResult)
				require.True(t, ok)
				assert.False(t, out.Applied, "unversioned applyEdit must not apply stale v1 ranges after %s", mode)
				assert.Empty(t, wireOut.Bytes(), "server must not send workspace/applyEdit for stale unversioned edit")
			})
		}
	})
}

// TestPreCancelledRequestAfterCoalescedDidChangeSkipsSnapshot verifies that a
// feature request already cancelled by $/cancelRequest before runDispatcher
// pops it replies -32800 immediately without waiting on reqSem and without
// materializing the unanalyzed v2 document left by ApplyChanges.
func TestPreCancelledRequestAfterCoalescedDidChangeSkipsSnapshot(t *testing.T) {
	t.Parallel()

	runScenario := func(t *testing.T, cancelReq bool) (resp RPCMessage, v2TableLookedUp bool) {
		t.Helper()

		var v2Hits atomic.Int32
		httpClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.Contains(req.URL.Path, "v2_cancel_probe_tbl") {
					v2Hits.Add(1)
				}

				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":404,"message":"not found"}}`)),
					Request:    req,
				}, nil
			}),
		}

		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "probe-proj"
		opts.DefaultDataset = "probe_ds"
		opts.CacheDir = t.TempDir()
		opts.BigQueryAPIEnabled = true
		opts.CostEstimationEnabled = false

		store, err := catalog.NewStore(opts, catalog.WithRestOptions(
			catalog.WithBaseURL("http://bigquery.invalid/bigquery/v2"),
			catalog.WithHTTPClient(httpClient),
			catalog.WithTokenProvider(staticTokenProvider),
		))
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		srv, err := NewServer(ServerOptions{
			Logger:            slog.New(slog.DiscardHandler),
			Store:             store,
			DefaultLSPOptions: opts,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = srv.Close() })

		_, initErr := srv.handleInitialize(t.Context(), nil)
		require.Nil(t, initErr)

		// When testing pre-cancellation, also fill reqSem completely to prove
		// dispatchFeatureRequest short-circuits BEFORE acquireReqSlot.
		if cancelReq {
			srv.reqSem = make(chan struct{}, 1)
			srv.reqSem <- struct{}{}
			t.Cleanup(func() { <-srv.reqSem })
		}

		var wireOut lockedBuffer
		tr := NewTransport(bytes.NewReader(nil), &wireOut)
		queue := newCommandQueue()
		const uri = "untitled:cancel_coalesce.sql"

		srv.routeInboundMessage(t.Context(), tr, queue, RPCMessage{
			JSONRPC: "2.0",
			Method:  "textDocument/didOpen",
			Params: mustMarshalParams(t, DidOpenTextDocumentParams{
				TextDocument: TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: "SELECT 1"},
			}),
		}, MessageKindNotification, func() {}, func() {})

		// v2 is superseded by v3 in queue, so dispatchQueuedNotification runs
		// ApplyChanges(v2) without materializing entry.snapshot.
		srv.routeInboundMessage(t.Context(), tr, queue, RPCMessage{
			JSONRPC: "2.0",
			Method:  "textDocument/didChange",
			Params: mustMarshalParams(t, DidChangeTextDocumentParams{
				TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: 2},
				ContentChanges: []TextDocumentContentChangeEvent{{Text: "SELECT * FROM `probe-proj.probe_ds.v2_cancel_probe_tbl`"}},
			}),
		}, MessageKindNotification, func() {}, func() {})

		srv.routeInboundMessage(t.Context(), tr, queue, RPCMessage{
			JSONRPC: "2.0",
			ID:      json.RawMessage("901"),
			Method:  "textDocument/semanticTokens/full",
			Params: mustMarshalParams(t, SemanticTokensParams{
				TextDocument: TextDocumentIdentifier{URI: uri},
			}),
		}, MessageKindRequest, func() {}, func() {})

		if cancelReq {
			srv.routeInboundMessage(t.Context(), tr, queue, RPCMessage{
				JSONRPC: "2.0",
				Method:  "$/cancelRequest",
				Params:  json.RawMessage(`{"id":901}`),
			}, MessageKindNotification, func() {}, func() {})
		}

		srv.routeInboundMessage(t.Context(), tr, queue, RPCMessage{
			JSONRPC: "2.0",
			Method:  "textDocument/didChange",
			Params: mustMarshalParams(t, DidChangeTextDocumentParams{
				TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: 3},
				ContentChanges: []TextDocumentContentChangeEvent{{Text: "SELECT 3 AS final"}},
			}),
		}, MessageKindNotification, func() {}, func() {})

		queue.Close()

		var dispatchWG, workerWG sync.WaitGroup
		dispatchWG.Add(1)
		srv.runDispatcher(t.Context(), tr, queue, &dispatchWG, &workerWG, func() {})
		workerWG.Wait()

		v2Ref := catalog.TableRef{Project: "probe-proj", Dataset: "probe_ds", Table: "v2_cancel_probe_tbl"}
		lookedUp := store.IsPending(v2Ref) || v2Hits.Load() > 0

		reader := NewTransport(bytes.NewReader(wireOut.Bytes()), io.Discard)
		for {
			frame, readErr := reader.ReadFrame()
			if errors.Is(readErr, io.EOF) {
				break
			}
			require.NoError(t, readErr)

			var msg RPCMessage
			require.NoError(t, json.Unmarshal(frame, &msg))
			if string(msg.ID) == "901" {
				resp = msg
			}
		}

		return resp, lookedUp
	}

	// Negative control: pre-cancelled request replies -32800 without materializing v2.
	cancelResp, cancelLookedUp := runScenario(t, true)
	require.NotNil(t, cancelResp.Error)
	assert.Equal(t, ErrCodeRequestCancelled, cancelResp.Error.Code)
	assert.False(t, cancelLookedUp, "pre-cancelled request must not materialize coalesced v2 snapshot")

	// Positive control: non-cancelled request DOES materialize v2 (proving the probe works).
	okResp, okLookedUp := runScenario(t, false)
	require.Nil(t, okResp.Error)
	assert.True(t, okLookedUp, "active request must materialize v2 snapshot and trigger its table lookup")
}

// TestCoalescedBurstInterleavedRequestDeterministic routes didOpen(v1),
// didChange(v2), semanticTokens/full, didChange(v3) into cmdQueue and asserts
// the request returns v2's exact tokens while diagnostics publish only v1 & v3.
func TestCoalescedBurstInterleavedRequestDeterministic(t *testing.T) {
	t.Parallel()

	srv := newCoalesceTestServer(t)
	const uri = "untitled:interleaved_burst.sql"

	var wireOut lockedBuffer
	tr := NewTransport(bytes.NewReader(nil), &wireOut)
	queue := newCommandQueue()

	srv.routeInboundMessage(t.Context(), tr, queue, didOpenMsg(t, uri, ""), MessageKindNotification, func() {}, func() {})
	srv.routeInboundMessage(t.Context(), tr, queue, notification(t, "textDocument/didChange", DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: 2},
		ContentChanges: []TextDocumentContentChangeEvent{{Text: "SELECT 2 AS second"}},
	}), MessageKindNotification, func() {}, func() {})
	srv.routeInboundMessage(t.Context(), tr, queue, RPCMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("77"),
		Method:  "textDocument/semanticTokens/full",
		Params:  mustMarshalParams(t, SemanticTokensParams{TextDocument: TextDocumentIdentifier{URI: uri}}),
	}, MessageKindRequest, func() {}, func() {})
	srv.routeInboundMessage(t.Context(), tr, queue, notification(t, "textDocument/didChange", DidChangeTextDocumentParams{
		TextDocument:   VersionedTextDocumentIdentifier{URI: uri, Version: 3},
		ContentChanges: []TextDocumentContentChangeEvent{{Text: "SELECT 3 AS third, 4 AS fourth"}},
	}), MessageKindNotification, func() {}, func() {})
	queue.Close()

	var dispatchWG, workerWG sync.WaitGroup
	dispatchWG.Add(1)
	srv.runDispatcher(t.Context(), tr, queue, &dispatchWG, &workerWG, func() {})
	workerWG.Wait()

	var (
		diagVersions []int
		tokResp      *RPCMessage
	)
	reader := NewTransport(bytes.NewReader(wireOut.Bytes()), io.Discard)
	for {
		frame, readErr := reader.ReadFrame()
		if errors.Is(readErr, io.EOF) {
			break
		}
		require.NoError(t, readErr)

		var msg RPCMessage
		require.NoError(t, json.Unmarshal(frame, &msg))
		switch {
		case msg.Method == "textDocument/publishDiagnostics":
			var p PublishDiagnosticsParams
			require.NoError(t, json.Unmarshal(msg.Params, &p))
			require.NotNil(t, p.Version)
			diagVersions = append(diagVersions, *p.Version)
		case string(msg.ID) == "77":
			cp := msg
			tokResp = &cp
		}
	}

	assert.Equal(t, []int{1, 3}, diagVersions, "diagnostics must publish only v1 and v3")
	require.NotNil(t, tokResp)
	require.Nil(t, tokResp.Error)

	var tokens SemanticTokens
	require.NoError(t, json.Unmarshal(tokResp.Result, &tokens))
	assert.Len(t, tokens.Data, 20, "interleaved request must return v2's 4 tokens (20 uint32s), not v1's 0 or v3's 7")
}
