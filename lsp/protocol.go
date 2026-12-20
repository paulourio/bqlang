// Package lsp implements a pure-Go JSON-RPC 2.0 / LSP 3.17 language server for
// BigQuery SQL and Jinja2/dbt templates.
//
// # Embedding
//
// Callers can run a Server in-process over any io.Reader / io.Writer pair
// (such as io.Pipe) without spawning a subprocess:
//
//	cr, sw := io.Pipe()
//	sr, cw := io.Pipe()
//	srv, err := lsp.NewServer(lsp.ServerOptions{
//		Store:             sharedStore,
//		TokenProvider:     tokenProvider,
//		DefaultLSPOptions: opts,
//		Logger:            logger,
//	})
//	if err != nil {
//		return err
//	}
//	defer srv.Close()
//	go srv.Serve(ctx, sr, sw)
//	// Speak Content-Length framed JSON-RPC 2.0 over (cr, cw).
//
// Serve returns on the LSP exit notification, on context cancellation, on
// Server.Close, or on reader EOF. It never calls os.Exit and never writes to
// os.Stdout or os.Stderr.
//
// # Client Settings Shape
//
// Both initialize.initializationOptions and workspace/didChangeConfiguration
// settings accept a JSON object with bqpls server settings in either
// snake_case (default_project, default_dataset,
// schema_dirs, bigquery_api_enabled, gcloud_path, cache_dir,
// cache_ttl_seconds, project_cache_ttl_seconds, diagnostics_enabled,
// require_partition_filter_severity, missing_partition_filter_severity,
// clustering_filter_severity, cost_estimation_enabled, cost_codelens_enabled,
// cost_status_bar_enabled, cost_hover_enabled, cost_diagnostic_severity,
// cost_warning_threshold_bytes, cost_warning_threshold_usd,
// cost_price_per_tib_usd, cost_currency_symbol, cost_dry_run_debounce_ms) or camelCase
// (defaultProject, defaultDataset, bigqueryApiEnabled, ...). The object may
// optionally be wrapped under a top-level "bqpls" or "lsp" key.
//
// # Custom Protocol Extensions
//
// In addition to standard LSP 3.17 methods, bqpls provides:
//   - bqpls/statements (request): top-level statement boundaries, kinds, and source slices.
//   - bqpls/queryCost (server-to-client notification): per-document dry-run / offline cost summary.
//   - bqpls/catalogSearch (server-to-client notification): catalog index search progress during table-path completion.
//   - bqpls/refreshCost (request): force a fresh dry-run cost estimate for an open document.
//   - bqpls/documentTables (request): tables read and written by an open document.
//   - Diagnostic.data (DiagnosticFixData): versioned quick-fix and noqa edits, sent only to
//     clients that declare publishDiagnostics.dataSupport.
//   - source.fixAll.bqpls code actions and the bqpls.applyFixAll / bqpls.explainRule commands.
//   - bqpls.refreshTable / bqpls.refreshCatalog commands: refetch cached table metadata.
//
// See PROTOCOL.md in this package for full wire schemas and the semantic token legend.
package lsp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/paulourio/bqlang/catalog"
)

// Standard JSON-RPC 2.0 and LSP 3.17 error codes.
const (
	ErrCodeParseError           = -32700
	ErrCodeInvalidRequest       = -32600
	ErrCodeMethodNotFound       = -32601
	ErrCodeInvalidParams        = -32602
	ErrCodeInternalError        = -32603
	ErrCodeServerNotInitialized = -32002
	ErrCodeRequestCancelled     = -32800
	ErrCodeContentModified      = -32801
)

// TextDocumentSyncKind values defined by LSP 3.17.
const (
	TextDocumentSyncNone        = 0
	TextDocumentSyncFull        = 1
	TextDocumentSyncIncremental = 2
)

// IDKind classifies a JSON-RPC 2.0 id field.
type IDKind uint8

// JSON-RPC 2.0 ID classification values.
const (
	IDAbsent IDKind = iota
	IDNull
	IDString
	IDNumber
	IDInvalid
)

// MessageKind classifies a decoded JSON-RPC 2.0 message.
type MessageKind uint8

// JSON-RPC 2.0 message classification values.
const (
	MessageKindInvalid MessageKind = iota
	MessageKindRequest
	MessageKindNotification
	MessageKindResponse
)

// ResponseError represents a JSON-RPC 2.0 error object.
type ResponseError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error implements the error interface.
func (e *ResponseError) Error() string {
	if e == nil {
		return ""
	}

	return fmt.Sprintf("jsonrpc error %d: %s", e.Code, e.Message)
}

// RPCMessage represents an incoming or outgoing JSON-RPC 2.0 envelope.
type RPCMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *ResponseError  `json:"error,omitempty"`
}

// SuccessResponse represents a JSON-RPC 2.0 success response without an error field.
type SuccessResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result"`
}

// ErrorResponse represents a JSON-RPC 2.0 error response without a result field.
type ErrorResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   *ResponseError  `json:"error"`
}

// RequestEnvelope represents an outgoing server-to-client JSON-RPC 2.0 request.
type RequestEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  any             `json:"params,omitempty"`
}

// NotificationEnvelope represents an outgoing JSON-RPC 2.0 notification.
type NotificationEnvelope struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// ClassifyAndNormalizeID validates a JSON-RPC 2.0 id value and returns a collision-free
// canonical map key ("s:..." for strings, "n:..." for numbers) along with its IDKind.
func ClassifyAndNormalizeID(raw json.RawMessage) (key string, kind IDKind) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", IDAbsent
	}

	if bytes.Equal(trimmed, []byte("null")) {
		return "", IDNull
	}

	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", IDInvalid
		}

		return "s:" + s, IDString
	}

	if trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9') {
		var n json.Number
		if err := json.Unmarshal(trimmed, &n); err != nil {
			return "", IDInvalid
		}

		numStr := string(trimmed)
		if strings.ContainsAny(numStr, " \t\r\n") {
			return "", IDInvalid
		}

		return "n:" + numStr, IDNumber
	}

	return "", IDInvalid
}

// Leave room for the rest of the 1 MiB response envelope even if JSON
// escaping expands every ID byte sixfold. Count the raw JSON token.
const maxRPCIDBytes = 128 << 10

// DecodeRPCMessage parses and validates a JSON-RPC 2.0 payload into an RPCMessage
// and MessageKind, returning a *ResponseError (-32700 or -32600) on invalid input.
func DecodeRPCMessage(payload []byte) (RPCMessage, MessageKind, *ResponseError) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return RPCMessage{}, MessageKindInvalid, &ResponseError{
			Code:    ErrCodeParseError,
			Message: "invalid JSON",
		}
	}

	if trimmed[0] != '{' {
		return RPCMessage{}, MessageKindInvalid, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: "JSON-RPC message must be a JSON object",
		}
	}

	var msg RPCMessage
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return RPCMessage{}, MessageKindInvalid, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: "invalid JSON-RPC message structure",
		}
	}

	// Reject before normalizing or echoing the ID, including on errors.
	if len(msg.ID) > maxRPCIDBytes {
		return RPCMessage{}, MessageKindInvalid, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: fmt.Sprintf("JSON-RPC id exceeds the limit of %d bytes", maxRPCIDBytes),
		}
	}

	if msg.JSONRPC != "2.0" {
		return msg, MessageKindInvalid, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: `jsonrpc version must be "2.0"`,
		}
	}

	return classifyRPCEnvelope(msg)
}

func classifyRPCEnvelope(msg RPCMessage) (RPCMessage, MessageKind, *ResponseError) {
	_, idKind := ClassifyAndNormalizeID(msg.ID)
	if idKind == IDInvalid {
		return msg, MessageKindInvalid, &ResponseError{
			Code:    ErrCodeInvalidRequest,
			Message: "invalid JSON-RPC id",
		}
	}

	if msg.Method != "" {
		switch idKind {
		case IDAbsent:
			return msg, MessageKindNotification, nil
		case IDString, IDNumber:
			return msg, MessageKindRequest, nil
		case IDNull, IDInvalid:
			return msg, MessageKindInvalid, &ResponseError{
				Code:    ErrCodeInvalidRequest,
				Message: "request id must be string or number",
			}
		}
	}

	hasResult := len(bytes.TrimSpace(msg.Result)) > 0
	hasError := msg.Error != nil
	if (hasResult || hasError) && idKind != IDAbsent {
		return msg, MessageKindResponse, nil
	}

	return msg, MessageKindInvalid, &ResponseError{
		Code:    ErrCodeInvalidRequest,
		Message: "missing method",
	}
}

// ClientInfo describes the connecting LSP client.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// WorkspaceFolder describes a workspace folder sent in initialize.
type WorkspaceFolder struct {
	URI  string `json:"uri"`
	Name string `json:"name"`
}

// SemanticTokensWorkspaceClientCapabilities declares client semantic token refresh support.
type SemanticTokensWorkspaceClientCapabilities struct {
	RefreshSupport bool `json:"refreshSupport,omitempty"`
}

// CodeLensWorkspaceClientCapabilities declares client code lens refresh support.
type CodeLensWorkspaceClientCapabilities struct {
	RefreshSupport bool `json:"refreshSupport,omitempty"`
}

// WorkspaceEditClientCapabilities declares client WorkspaceEdit support.
type WorkspaceEditClientCapabilities struct {
	DocumentChanges bool `json:"documentChanges,omitempty"`
}

// DidChangeWatchedFilesClientCapabilities declares whether the client accepts
// file watchers registered with client/registerCapability.
type DidChangeWatchedFilesClientCapabilities struct {
	DynamicRegistration    bool `json:"dynamicRegistration,omitempty"`
	RelativePatternSupport bool `json:"relativePatternSupport,omitempty"`
}

// WorkspaceClientCapabilities declares workspace-level client capabilities.
type WorkspaceClientCapabilities struct {
	ApplyEdit             bool                                       `json:"applyEdit,omitempty"`
	WorkspaceEdit         *WorkspaceEditClientCapabilities           `json:"workspaceEdit,omitempty"`
	SemanticTokens        *SemanticTokensWorkspaceClientCapabilities `json:"semanticTokens,omitempty"`
	CodeLens              *CodeLensWorkspaceClientCapabilities       `json:"codeLens,omitempty"`
	DidChangeWatchedFiles *DidChangeWatchedFilesClientCapabilities   `json:"didChangeWatchedFiles,omitempty"`
}

// Registration is one capability in a client/registerCapability request.
type Registration struct {
	ID              string `json:"id"`
	Method          string `json:"method"`
	RegisterOptions any    `json:"registerOptions,omitempty"`
}

// RegistrationParams carries the parameters of client/registerCapability.
type RegistrationParams struct {
	Registrations []Registration `json:"registrations"`
}

// RelativePattern is a glob pattern relative to a base URI (LSP 3.17).
type RelativePattern struct {
	BaseURI string `json:"baseUri"`
	Pattern string `json:"pattern"`
}

// FileSystemWatcher is one watcher of a workspace/didChangeWatchedFiles
// registration. GlobPattern is a string pattern or a RelativePattern.
type FileSystemWatcher struct {
	GlobPattern any `json:"globPattern"`
}

// DidChangeWatchedFilesRegistrationOptions lists the files a client watches.
type DidChangeWatchedFilesRegistrationOptions struct {
	Watchers []FileSystemWatcher `json:"watchers"`
}

// FileEvent is one change in workspace/didChangeWatchedFiles.
type FileEvent struct {
	URI string `json:"uri"`
	// Type is 1 for created, 2 for changed and 3 for deleted.
	Type int `json:"type"`
}

// DidChangeWatchedFilesParams carries workspace/didChangeWatchedFiles.
type DidChangeWatchedFilesParams struct {
	Changes []FileEvent `json:"changes"`
}

// DiagnosticTagSupport lists the diagnostic tags a client renders.
type DiagnosticTagSupport struct {
	ValueSet []DiagnosticTag `json:"valueSet"`
}

// PublishDiagnosticsClientCapabilities declares client publishDiagnostics support.
type PublishDiagnosticsClientCapabilities struct {
	TagSupport             *DiagnosticTagSupport `json:"tagSupport,omitempty"`
	VersionSupport         bool                  `json:"versionSupport,omitempty"`
	CodeDescriptionSupport bool                  `json:"codeDescriptionSupport,omitempty"`
	DataSupport            bool                  `json:"dataSupport,omitempty"`
}

// CodeActionKindValueSet lists the code action kinds a client understands.
type CodeActionKindValueSet struct {
	ValueSet []string `json:"valueSet"`
}

// CodeActionLiteralSupport declares that a client accepts CodeAction literals.
type CodeActionLiteralSupport struct {
	CodeActionKind CodeActionKindValueSet `json:"codeActionKind"`
}

// CodeActionResolveSupport lists CodeAction properties a client can resolve lazily.
type CodeActionResolveSupport struct {
	Properties []string `json:"properties"`
}

// CodeActionClientCapabilities declares client textDocument/codeAction support.
type CodeActionClientCapabilities struct {
	CodeActionLiteralSupport *CodeActionLiteralSupport `json:"codeActionLiteralSupport,omitempty"`
	IsPreferredSupport       bool                      `json:"isPreferredSupport,omitempty"`
	DataSupport              bool                      `json:"dataSupport,omitempty"`
	ResolveSupport           *CodeActionResolveSupport `json:"resolveSupport,omitempty"`
}

// DocumentSymbolClientCapabilities declares client document symbol support.
type DocumentSymbolClientCapabilities struct {
	HierarchicalDocumentSymbolSupport bool `json:"hierarchicalDocumentSymbolSupport,omitempty"`
}

// ParameterInformationClientCapabilities declares client parameter label capabilities.
type ParameterInformationClientCapabilities struct {
	LabelOffsetSupport bool `json:"labelOffsetSupport,omitempty"`
}

// SignatureInformationClientCapabilities declares client signature information capabilities.
type SignatureInformationClientCapabilities struct {
	DocumentationFormat    []string                                `json:"documentationFormat,omitempty"`
	ParameterInformation   *ParameterInformationClientCapabilities `json:"parameterInformation,omitempty"`
	ActiveParameterSupport bool                                    `json:"activeParameterSupport,omitempty"`
}

// SignatureHelpClientCapabilities declares client signature help support.
type SignatureHelpClientCapabilities struct {
	SignatureInformation *SignatureInformationClientCapabilities `json:"signatureInformation,omitempty"`
	ContextSupport       bool                                    `json:"contextSupport,omitempty"`
}

// TextDocumentClientCapabilities declares text-document client capabilities.
type TextDocumentClientCapabilities struct {
	DocumentSymbol     *DocumentSymbolClientCapabilities     `json:"documentSymbol,omitempty"`
	SignatureHelp      *SignatureHelpClientCapabilities      `json:"signatureHelp,omitempty"`
	PublishDiagnostics *PublishDiagnosticsClientCapabilities `json:"publishDiagnostics,omitempty"`
	CodeAction         *CodeActionClientCapabilities         `json:"codeAction,omitempty"`
}

// ClientCapabilities represents LSP 3.17 client capabilities.
type ClientCapabilities struct {
	Workspace    *WorkspaceClientCapabilities    `json:"workspace,omitempty"`
	TextDocument *TextDocumentClientCapabilities `json:"textDocument,omitempty"`
}

// InitializeParams carries parameters for the initialize request.
type InitializeParams struct {
	ProcessID             *int               `json:"processId,omitempty"`
	ClientInfo            *ClientInfo        `json:"clientInfo,omitempty"`
	RootPath              string             `json:"rootPath,omitempty"`
	RootURI               string             `json:"rootUri,omitempty"`
	InitializationOptions json.RawMessage    `json:"initializationOptions,omitempty"`
	Capabilities          ClientCapabilities `json:"capabilities"`
	WorkspaceFolders      []WorkspaceFolder  `json:"workspaceFolders,omitempty"`
}

// DidChangeConfigurationParams carries parameters for workspace/didChangeConfiguration.
type DidChangeConfigurationParams struct {
	Settings json.RawMessage `json:"settings"`
}

// ServerInfo describes this language server in InitializeResult.
type ServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

// SaveOptions configures textDocument/didSave notifications.
type SaveOptions struct {
	IncludeText bool `json:"includeText"`
}

// TextDocumentSyncOptions configures document synchronization behavior.
type TextDocumentSyncOptions struct {
	OpenClose bool         `json:"openClose,omitempty"`
	Change    int          `json:"change,omitempty"`
	Save      *SaveOptions `json:"save,omitempty"`
}

// CompletionOptions configures server completion behavior.
type CompletionOptions struct {
	TriggerCharacters []string `json:"triggerCharacters,omitempty"`
}

// SignatureHelpOptions configures server signature help behavior.
type SignatureHelpOptions struct {
	TriggerCharacters   []string `json:"triggerCharacters,omitempty"`
	RetriggerCharacters []string `json:"retriggerCharacters,omitempty"`
}

// SemanticTokensFullOptions configures full semantic token and delta support.
type SemanticTokensFullOptions struct {
	Delta bool `json:"delta"`
}

// SemanticTokensLegend describes the token types and modifiers emitted by the server.
type SemanticTokensLegend struct {
	TokenTypes     []string `json:"tokenTypes"`
	TokenModifiers []string `json:"tokenModifiers"`
}

// SemanticTokensEdit describes a single splice into a previous semantic token slice.
type SemanticTokensEdit struct {
	Start       uint32   `json:"start"`
	DeleteCount uint32   `json:"deleteCount"`
	Data        []uint32 `json:"data,omitempty"`
}

// DiagnosticSeverity matches LSP 3.17 DiagnosticSeverity values.
type DiagnosticSeverity int

// LSP 3.17 diagnostic severity constants.
const (
	SeverityError       DiagnosticSeverity = 1
	SeverityWarning     DiagnosticSeverity = 2
	SeverityInformation DiagnosticSeverity = 3
	SeverityHint        DiagnosticSeverity = 4
)

// DiagnosticTag matches LSP 3.17 DiagnosticTag values.
type DiagnosticTag int

// LSP 3.17 diagnostic tag constants.
const (
	DiagnosticTagUnnecessary DiagnosticTag = 1
	DiagnosticTagDeprecated  DiagnosticTag = 2
)

// CodeDescription links a diagnostic code to its documentation page.
type CodeDescription struct {
	Href string `json:"href"`
}

// Diagnostic represents an LSP 3.17 diagnostic published by the server.
//
// Tags, CodeDescription, and Data are only populated when the client
// advertises the matching textDocument.publishDiagnostics capability.
type Diagnostic struct {
	Range           Range              `json:"range"`
	Severity        DiagnosticSeverity `json:"severity,omitempty"`
	Code            string             `json:"code,omitempty"`
	CodeDescription *CodeDescription   `json:"codeDescription,omitempty"`
	Source          string             `json:"source,omitempty"`
	Message         string             `json:"message"`
	Tags            []DiagnosticTag    `json:"tags,omitempty"`
	Data            json.RawMessage    `json:"data,omitempty"`
}

// DiagnosticFixDataVersion is the schema version of DiagnosticFixData.
const DiagnosticFixDataVersion = 1

// ByteEdit replaces the UTF-8 byte span [Start, End) of one document version with NewText.
type ByteEdit struct {
	Start   int    `json:"s"`
	End     int    `json:"e"`
	NewText string `json:"t"`
}

// FixData is one candidate fix carried in DiagnosticFixData.
type FixData struct {
	Title         string     `json:"title"`
	Applicability string     `json:"applicability"`
	Edits         []ByteEdit `json:"edits"`
}

// DiagnosticFixData is the payload bqpls stores in Diagnostic.Data. Its byte
// offsets are only valid against document version DocVersion; any other
// version makes the server recompute fixes against the current text.
type DiagnosticFixData struct {
	Schema     int       `json:"v"`
	DocVersion int       `json:"docVersion"`
	ContentGen uint64    `json:"contentGen,omitempty"`
	Code       string    `json:"code"`
	Fixes      []FixData `json:"fixes,omitempty"`
	Noqa       *ByteEdit `json:"noqa,omitempty"`
}

// SemanticTokensOptions configures semantic token provider capabilities.
type SemanticTokensOptions struct {
	Legend SemanticTokensLegend       `json:"legend"`
	Range  bool                       `json:"range,omitempty"`
	Full   *SemanticTokensFullOptions `json:"full,omitempty"`
}

// CodeLensOptions configures server code lens capabilities.
type CodeLensOptions struct {
	ResolveProvider bool `json:"resolveProvider,omitempty"`
}

// CodeActionOptions configures server code action capabilities.
type CodeActionOptions struct {
	CodeActionKinds []string `json:"codeActionKinds,omitempty"`
	ResolveProvider bool     `json:"resolveProvider,omitempty"`
}

// CodeActionProvider is ServerCapabilities.codeActionProvider. LSP 3.17
// allows CodeActionOptions only for clients that declare
// codeActionLiteralSupport; for other clients the server sends the literal
// true, which is how a nil Options field marshals.
type CodeActionProvider struct {
	*CodeActionOptions
}

// MarshalJSON encodes the options object, or true when Options is nil.
func (p CodeActionProvider) MarshalJSON() ([]byte, error) {
	if p.CodeActionOptions == nil {
		return []byte("true"), nil
	}

	return json.Marshal(p.CodeActionOptions)
}

// UnmarshalJSON accepts a boolean or a CodeActionOptions object.
func (p *CodeActionProvider) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("true")) || bytes.Equal(trimmed, []byte("false")) {
		p.CodeActionOptions = nil

		return nil
	}

	var opts CodeActionOptions
	if err := json.Unmarshal(trimmed, &opts); err != nil {
		return fmt.Errorf("codeActionProvider: %w", err)
	}

	p.CodeActionOptions = &opts

	return nil
}

// ExecuteCommandOptions lists the commands served by workspace/executeCommand.
type ExecuteCommandOptions struct {
	Commands []string `json:"commands"`
}

// ExperimentalCapabilities declares custom server protocol extensions.
type ExperimentalCapabilities struct {
	BQPLSStatements     bool `json:"bqplsStatements,omitempty"`
	BQPLSDocumentTables bool `json:"bqplsDocumentTables,omitempty"`
	BQPLSCatalogSearch  bool `json:"bqplsCatalogSearch,omitempty"`
}

// CatalogSearchProgress carries parameters for the bqpls/catalogSearch
// server-to-client notification emitted during table-path completion.
type CatalogSearchProgress struct {
	URI      string                `json:"uri"`
	Query    string                `json:"query"`
	Phase    catalog.SearchPhase   `json:"phase"`
	Matches  int                   `json:"matches"`
	Coverage catalog.IndexCoverage `json:"coverage"`
	Error    string                `json:"error,omitempty"`
}

// DocumentTablesParams carries parameters for bqpls/documentTables.
type DocumentTablesParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	// ExtraRefs are table names found outside the document, such as in a
	// user's instruction; they resolve with the document's defaults.
	ExtraRefs []string `json:"extraRefs,omitempty"`
	// OmitColumns leaves every table's columns out of the reply: meta keeps
	// its type, partitioning, clustering and counts, and columns is null.
	OmitColumns bool `json:"omitColumns,omitempty"`
}

// DocumentTablesResult is the result of bqpls/documentTables.
type DocumentTablesResult struct {
	Tables []DocumentTableEntry `json:"tables"`
	Extra  []ExtraTableEntry    `json:"extra"`
	// Truncated reports that a bound cut the result: the table list, or the
	// columns of at least one table, by the per-table cap or the reply's
	// column or text budget.
	Truncated bool `json:"truncated"`
}

// DocumentTableEntry is one table a statement reads or writes.
type DocumentTableEntry struct {
	Ref  string `json:"ref"`
	Role string `json:"role"`
	// Statement indexes the result of bqpls/statements.
	Statement int            `json:"statement"`
	Meta      *TableMetaInfo `json:"meta"`
}

// ExtraTableEntry is one table named in DocumentTablesParams.ExtraRefs.
type ExtraTableEntry struct {
	Ref  string         `json:"ref"`
	Meta *TableMetaInfo `json:"meta"`
}

// TableMetaInfo is a table's cached metadata.
type TableMetaInfo struct {
	Type                   string                 `json:"type"`
	Columns                []TableColumnInfo      `json:"columns"`
	ColumnsTruncated       bool                   `json:"columnsTruncated,omitempty"`
	Partitioning           *TablePartitioningInfo `json:"partitioning,omitempty"`
	Clustering             []string               `json:"clustering,omitempty"`
	RequirePartitionFilter bool                   `json:"requirePartitionFilter"`
	NumRows                *int64                 `json:"numRows,omitempty"`
	NumBytes               *int64                 `json:"numBytes,omitempty"`
}

// TableColumnInfo is one column; RECORD columns list their fields.
type TableColumnInfo struct {
	Name        string            `json:"name"`
	Type        string            `json:"type"`
	Mode        string            `json:"mode,omitempty"`
	Description string            `json:"description,omitempty"`
	Fields      []TableColumnInfo `json:"fields,omitempty"`
}

// TablePartitioningInfo describes how a table is partitioned. Kind is
// "time" (Type is DAY, HOUR, MONTH or YEAR and Field the column),
// "ingestion" (time partitioning on _PARTITIONTIME, with no Field), or
// "range" (integer-range partitioning on Field).
type TablePartitioningInfo struct {
	Kind  string `json:"kind"`
	Type  string `json:"type,omitempty"`
	Field string `json:"field,omitempty"`
}

// ServerCapabilities declares supported LSP 3.17 capabilities.
type ServerCapabilities struct {
	TextDocumentSync           *TextDocumentSyncOptions  `json:"textDocumentSync,omitempty"`
	CompletionProvider         *CompletionOptions        `json:"completionProvider,omitempty"`
	InlineCompletionProvider   bool                      `json:"inlineCompletionProvider,omitempty"`
	HoverProvider              bool                      `json:"hoverProvider,omitempty"`
	SignatureHelpProvider      *SignatureHelpOptions     `json:"signatureHelpProvider,omitempty"`
	DefinitionProvider         bool                      `json:"definitionProvider,omitempty"`
	DocumentSymbolProvider     bool                      `json:"documentSymbolProvider,omitempty"`
	CodeActionProvider         *CodeActionProvider       `json:"codeActionProvider,omitempty"`
	CodeLensProvider           *CodeLensOptions          `json:"codeLensProvider,omitempty"`
	DocumentFormattingProvider bool                      `json:"documentFormattingProvider,omitempty"`
	ExecuteCommandProvider     *ExecuteCommandOptions    `json:"executeCommandProvider,omitempty"`
	SemanticTokensProvider     *SemanticTokensOptions    `json:"semanticTokensProvider,omitempty"`
	Experimental               *ExperimentalCapabilities `json:"experimental,omitempty"`
}

// InitializeResult is returned by initialize.
type InitializeResult struct {
	Capabilities ServerCapabilities `json:"capabilities"`
	ServerInfo   *ServerInfo        `json:"serverInfo,omitempty"`
}

// TextDocumentIdentifier identifies a text document by URI.
type TextDocumentIdentifier struct {
	URI string `json:"uri"`
}

// VersionedTextDocumentIdentifier identifies a specific version of a text document.
type VersionedTextDocumentIdentifier struct {
	URI     string `json:"uri"`
	Version int    `json:"version"`
}

// TextDocumentItem represents an opened text document.
type TextDocumentItem struct {
	URI        string `json:"uri"`
	LanguageID string `json:"languageId"`
	Version    int    `json:"version"`
	Text       string `json:"text"`
}

// DidOpenTextDocumentParams carries parameters for textDocument/didOpen.
type DidOpenTextDocumentParams struct {
	TextDocument TextDocumentItem `json:"textDocument"`
}

// TextDocumentContentChangeEvent describes an incremental or full document change.
type TextDocumentContentChangeEvent struct {
	Range       *Range `json:"range,omitempty"`
	RangeLength *int   `json:"rangeLength,omitempty"`
	Text        string `json:"text"`
}

// DidChangeTextDocumentParams carries parameters for textDocument/didChange.
type DidChangeTextDocumentParams struct {
	TextDocument   VersionedTextDocumentIdentifier  `json:"textDocument"`
	ContentChanges []TextDocumentContentChangeEvent `json:"contentChanges"`
}

// DidSaveTextDocumentParams carries parameters for textDocument/didSave.
type DidSaveTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Text         *string                `json:"text,omitempty"`
}

// DidCloseTextDocumentParams carries parameters for textDocument/didClose.
type DidCloseTextDocumentParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// HoverParams carries parameters for textDocument/hover.
type HoverParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// SignatureHelpContext carries optional trigger context for textDocument/signatureHelp.
type SignatureHelpContext struct {
	TriggerKind      int    `json:"triggerKind"`
	TriggerCharacter string `json:"triggerCharacter,omitempty"`
	IsRetrigger      bool   `json:"isRetrigger,omitempty"`
}

// SignatureHelpParams carries parameters for textDocument/signatureHelp.
type SignatureHelpParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
	Context      *SignatureHelpContext  `json:"context,omitempty"`
}

// CompletionContext carries optional completion trigger context.
type CompletionContext struct {
	TriggerKind      int    `json:"triggerKind"`
	TriggerCharacter string `json:"triggerCharacter,omitempty"`
}

// CompletionParams carries parameters for textDocument/completion.
type CompletionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
	Context      *CompletionContext     `json:"context,omitempty"`
}

// DefinitionParams carries parameters for textDocument/definition.
type DefinitionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Position     Position               `json:"position"`
}

// DocumentSymbolParams carries parameters for textDocument/documentSymbol.
type DocumentSymbolParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// CodeLensParams carries parameters for textDocument/codeLens.
type CodeLensParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// RefreshCostParams carries parameters for the custom bqpls/refreshCost request.
type RefreshCostParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// Position represents a 0-based UTF-16 line and character offset in a text document.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range represents a half-open UTF-16 text range [Start, End) in a text document.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// StatementsParams carries parameters for the custom bqpls/statements request.
type StatementsParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// StatementKind classifies a top-level BigQuery SQL statement into a coarse category.
type StatementKind string

// Supported StatementKind values returned by bqpls/statements.
const (
	StatementKindQuery  StatementKind = "QUERY"
	StatementKindDML    StatementKind = "DML"
	StatementKindDDL    StatementKind = "DDL"
	StatementKindScript StatementKind = "SCRIPT"
	StatementKindCall   StatementKind = "CALL"
	StatementKindExport StatementKind = "EXPORT"
	StatementKindLoad   StatementKind = "LOAD"
	StatementKindOther  StatementKind = "OTHER"
)

// StatementInfo describes one top-level SQL statement returned by bqpls/statements.
type StatementInfo struct {
	Range Range         `json:"range"`
	Kind  StatementKind `json:"kind"`
	Text  string        `json:"text"`
}

// StatementsResult is returned by the custom bqpls/statements request.
type StatementsResult struct {
	Statements []StatementInfo `json:"statements"`
}

// FormattingOptions configures textDocument/formatting behavior.
// TabSize supplies the indentation width when neither .bqlang/config.toml nor
// an in-file directive explicitly sets format.indentation. Pointer fields
// distinguish an omitted LSP option (nil, keeping bqfmt defaults) from an
// explicit client value. InsertSpaces is currently ignored (bqfmt emits spaces).
type FormattingOptions struct {
	TabSize                int   `json:"tabSize"`
	InsertSpaces           bool  `json:"insertSpaces"`
	TrimTrailingWhitespace *bool `json:"trimTrailingWhitespace,omitempty"`
	InsertFinalNewline     *bool `json:"insertFinalNewline,omitempty"`
	TrimFinalNewlines      *bool `json:"trimFinalNewlines,omitempty"`
}

// DocumentFormattingParams carries parameters for textDocument/formatting.
type DocumentFormattingParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Options      FormattingOptions      `json:"options"`
}

// TextEdit represents a textual edit returned by formatting.
type TextEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// Code action kinds produced by bqpls.
const (
	CodeActionKindQuickFix          = "quickfix"
	CodeActionKindSourceFixAll      = "source.fixAll"
	CodeActionKindSourceFixAllBQPLS = "source.fixAll.bqpls"
)

// Commands served by workspace/executeCommand.
const (
	CommandApplyFixAll = "bqpls.applyFixAll"
	CommandExplainRule = "bqpls.explainRule"
	// CommandRefreshTable discards the cached metadata of one table.
	CommandRefreshTable = "bqpls.refreshTable"
	// CommandRefreshCatalog discards the cached metadata of every table.
	CommandRefreshCatalog = "bqpls.refreshCatalog"
)

// CodeActionContext carries the diagnostics and kind filter of a code action request.
// Diagnostics stay raw so foreign diagnostics (for example with numeric codes)
// never fail decoding and can be echoed back verbatim.
type CodeActionContext struct {
	Diagnostics []json.RawMessage `json:"diagnostics"`
	Only        []string          `json:"only,omitempty"`
	TriggerKind int               `json:"triggerKind,omitempty"`
}

// CodeActionParams carries parameters for textDocument/codeAction.
type CodeActionParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Range        Range                  `json:"range"`
	Context      CodeActionContext      `json:"context"`
}

// TextDocumentEdit groups edits against one specific document version.
type TextDocumentEdit struct {
	TextDocument VersionedTextDocumentIdentifier `json:"textDocument"`
	Edits        []TextEdit                      `json:"edits"`
}

// WorkspaceEdit represents changes to many resources. bqpls fills
// DocumentChanges (version-guarded) when the client supports it and Changes
// otherwise.
type WorkspaceEdit struct {
	Changes         map[string][]TextEdit `json:"changes,omitempty"`
	DocumentChanges []TextDocumentEdit    `json:"documentChanges,omitempty"`
}

// Command represents a reference to a server or client command.
type Command struct {
	Title     string `json:"title"`
	Command   string `json:"command"`
	Arguments []any  `json:"arguments,omitempty"`
}

// CodeAction represents an LSP 3.17 code action literal.
type CodeAction struct {
	Title       string            `json:"title"`
	Kind        string            `json:"kind,omitempty"`
	Diagnostics []json.RawMessage `json:"diagnostics,omitempty"`
	IsPreferred bool              `json:"isPreferred,omitempty"`
	Edit        *WorkspaceEdit    `json:"edit,omitempty"`
	Command     *Command          `json:"command,omitempty"`
	Data        json.RawMessage   `json:"data,omitempty"`
}

// CodeActionData is the payload of a deferred source.fixAll.bqpls action,
// resolved by codeAction/resolve.
type CodeActionData struct {
	Schema     int    `json:"v"`
	Kind       string `json:"kind"`
	URI        string `json:"uri"`
	DocVersion int    `json:"docVersion"`
	ContentGen uint64 `json:"contentGen,omitempty"`
}

// ExecuteCommandParams carries parameters for workspace/executeCommand.
type ExecuteCommandParams struct {
	Command   string            `json:"command"`
	Arguments []json.RawMessage `json:"arguments,omitempty"`
}

// ApplyWorkspaceEditParams carries parameters for the server-to-client
// workspace/applyEdit request.
type ApplyWorkspaceEditParams struct {
	Label string        `json:"label,omitempty"`
	Edit  WorkspaceEdit `json:"edit"`
}

// ApplyWorkspaceEditResult is the client's reply to workspace/applyEdit.
type ApplyWorkspaceEditResult struct {
	Applied       bool   `json:"applied"`
	FailureReason string `json:"failureReason,omitempty"`
}

// RuleExplanation is returned by the bqpls.explainRule command.
type RuleExplanation struct {
	Code            string          `json:"code"`
	Slug            string          `json:"slug"`
	Aliases         []string        `json:"aliases,omitempty"`
	Name            string          `json:"name"`
	Description     string          `json:"description"`
	Category        string          `json:"category"`
	DefaultSeverity string          `json:"defaultSeverity"`
	DefaultEnabled  bool            `json:"defaultEnabled"`
	Resolution      string          `json:"resolution"`
	Fixability      string          `json:"fixability"`
	Tags            []DiagnosticTag `json:"tags,omitempty"`
	DocURL          string          `json:"docUrl,omitempty"`
	Implemented     bool            `json:"implemented"`
	// Rationale and Examples come from the same rule docs as the generated
	// rule reference (linter/ruledocs).
	Rationale string                   `json:"rationale,omitempty"`
	Examples  []RuleExplanationExample `json:"examples,omitempty"`
	Markdown  string                   `json:"markdown"`
}

// RuleExplanationExample pairs SQL a rule reports with SQL it accepts.
type RuleExplanationExample struct {
	Title    string `json:"title,omitempty"`
	Reported string `json:"reported"`
	Accepted string `json:"accepted"`
}

// SemanticTokensParams carries parameters for textDocument/semanticTokens/full.
type SemanticTokensParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
}

// SemanticTokensDeltaParams carries parameters for textDocument/semanticTokens/full/delta.
type SemanticTokensDeltaParams struct {
	TextDocument     TextDocumentIdentifier `json:"textDocument"`
	PreviousResultID string                 `json:"previousResultId"`
}

// SemanticTokensRangeParams carries parameters for textDocument/semanticTokens/range.
type SemanticTokensRangeParams struct {
	TextDocument TextDocumentIdentifier `json:"textDocument"`
	Range        Range                  `json:"range"`
}

// SemanticTokens represents the LSP SemanticTokens union member (never includes edits).
type SemanticTokens struct {
	ResultID string   `json:"resultId,omitempty"`
	Data     []uint32 `json:"data"`
}

// SemanticTokensDelta represents the LSP SemanticTokensDelta union member (never includes data).
type SemanticTokensDelta struct {
	ResultID string               `json:"resultId,omitempty"`
	Edits    []SemanticTokensEdit `json:"edits"`
}

// PublishDiagnosticsParams carries parameters for textDocument/publishDiagnostics.
type PublishDiagnosticsParams struct {
	URI         string       `json:"uri"`
	Version     *int         `json:"version,omitempty"`
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// MessageTypeWarning is the window/showMessage type of a warning.
const MessageTypeWarning = 2

// ShowMessageParams carries parameters for window/showMessage.
type ShowMessageParams struct {
	Type    int    `json:"type"`
	Message string `json:"message"`
}

// CancelParams carries parameters for $/cancelRequest.
type CancelParams struct {
	ID json.RawMessage `json:"id"`
}

// InlineCompletionParams carries parameters for the LSP 3.18 request
// textDocument/inlineCompletion.
type InlineCompletionParams struct {
	TextDocument TextDocumentIdentifier  `json:"textDocument"`
	Position     Position                `json:"position"`
	Context      InlineCompletionContext `json:"context"`
}

// InlineCompletionContext says why the client asked: 1 when the user
// invoked it, 2 when the client asked automatically while the user typed.
type InlineCompletionContext struct {
	TriggerKind int `json:"triggerKind"`
}

// InlineCompletionList is the result of textDocument/inlineCompletion. The
// first item is the suggestion an editor shows; the rest are alternatives.
type InlineCompletionList struct {
	Items []InlineCompletionItem `json:"items"`
}

// InlineCompletionItem is ghost text inserted at the request position.
type InlineCompletionItem struct {
	InsertText string `json:"insertText"`
}
