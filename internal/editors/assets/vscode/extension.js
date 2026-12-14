'use strict';

const vscode = require('vscode');
const cp = require('child_process');
const fs = require('fs');
const path = require('path');
const process = require('process');

const DEFAULT_BQPLS_PATH = "__BQPLS_BIN_PATH__";
const EXTENSION_VERSION = "__BQPLS_VERSION__";
const LANGUAGE_ID = 'bqlang';

const TOKEN_TYPES = [
  'namespace',
  'class',
  'function',
  'variable',
  'property',
  'parameter',
  'keyword',
  'type',
  'string',
  'number',
  'comment',
  'operator',
  'macro',
  'enumMember'
];

const TOKEN_MODIFIERS = [
  'declaration',
  'readonly',
  'defaultLibrary',
  'partitioned',
  'clustered',
  'pseudo',
  'modification'
];

const SEMANTIC_LEGEND = new vscode.SemanticTokensLegend(TOKEN_TYPES, TOKEN_MODIFIERS);

function toLspPosition(pos) {
  return { line: pos.line, character: pos.character };
}

function toLspRange(range) {
  return {
    start: toLspPosition(range.start),
    end: toLspPosition(range.end)
  };
}

function fromLspPosition(pos) {
  return new vscode.Position(pos.line || 0, pos.character || 0);
}

function fromLspRange(range) {
  if (!range || !range.start || !range.end) {
    return new vscode.Range(0, 0, 0, 0);
  }
  return new vscode.Range(fromLspPosition(range.start), fromLspPosition(range.end));
}

function mapDiagnosticSeverity(severity) {
  switch (severity) {
    case 1:
      return vscode.DiagnosticSeverity.Error;
    case 2:
      return vscode.DiagnosticSeverity.Warning;
    case 3:
      return vscode.DiagnosticSeverity.Information;
    case 4:
      return vscode.DiagnosticSeverity.Hint;
    default:
      return vscode.DiagnosticSeverity.Warning;
  }
}

function mapDiagnosticTags(tags) {
  if (!Array.isArray(tags)) {
    return [];
  }
  const out = [];
  for (const tag of tags) {
    if (tag === 1) {
      out.push(vscode.DiagnosticTag.Unnecessary);
    } else if (tag === 2) {
      out.push(vscode.DiagnosticTag.Deprecated);
    }
  }
  return out;
}

// Raw LSP diagnostics keyed by the vscode.Diagnostic built from them, so code
// action requests can echo `data` (versioned fix payloads) back to bqpls.
const rawDiagnostics = new WeakMap();
// Raw LSP code actions keyed by the vscode.CodeAction built from them, so
// resolveCodeAction can send the deferred action back to bqpls.
const rawCodeActions = new WeakMap();

function convertLspDiagnostic(d) {
  const diag = new vscode.Diagnostic(fromLspRange(d.range), d.message || '', mapDiagnosticSeverity(d.severity));
  if (d.source) {
    diag.source = d.source;
  }
  if (d.code !== undefined && d.code !== null && d.code !== '') {
    if (d.codeDescription && typeof d.codeDescription.href === 'string' && d.codeDescription.href) {
      diag.code = { value: d.code, target: vscode.Uri.parse(d.codeDescription.href) };
    } else {
      diag.code = d.code;
    }
  }
  const tags = mapDiagnosticTags(d.tags);
  if (tags.length > 0) {
    diag.tags = tags;
  }
  rawDiagnostics.set(diag, d);
  return diag;
}

function documentVersionFor(uriStr) {
  const doc = vscode.workspace.textDocuments.find((d) => d.uri.toString() === uriStr);
  return doc ? doc.version : undefined;
}

// Converts an LSP WorkspaceEdit. Version-guarded documentChanges whose version
// no longer matches the open buffer are dropped, so stale fixes never apply.
function toWorkspaceEdit(lspEdit) {
  const we = new vscode.WorkspaceEdit();
  if (!lspEdit) {
    return we;
  }
  const add = (uriStr, edits) => {
    const uri = vscode.Uri.parse(uriStr);
    for (const ed of edits || []) {
      we.replace(uri, fromLspRange(ed.range), ed.newText || '');
    }
  };
  if (Array.isArray(lspEdit.documentChanges)) {
    for (const change of lspEdit.documentChanges) {
      if (!change || !change.textDocument || !Array.isArray(change.edits)) {
        continue;
      }
      const uriStr = change.textDocument.uri;
      const want = change.textDocument.version;
      if (Number.isInteger(want) && documentVersionFor(uriStr) !== want) {
        continue;
      }
      add(uriStr, change.edits);
    }
  } else if (lspEdit.changes && typeof lspEdit.changes === 'object') {
    for (const [uriStr, edits] of Object.entries(lspEdit.changes)) {
      add(uriStr, edits);
    }
  }
  return we;
}

function textEditsFor(lspEdit, uriStr) {
  if (!lspEdit) {
    return [];
  }
  let edits = [];
  if (Array.isArray(lspEdit.documentChanges)) {
    for (const change of lspEdit.documentChanges) {
      if (change && change.textDocument && change.textDocument.uri === uriStr) {
        const want = change.textDocument.version;
        if (Number.isInteger(want) && documentVersionFor(uriStr) !== want) {
          return [];
        }
        edits = edits.concat(change.edits || []);
      }
    }
  } else if (lspEdit.changes && Array.isArray(lspEdit.changes[uriStr])) {
    edits = lspEdit.changes[uriStr];
  }
  return edits.map((ed) => vscode.TextEdit.replace(fromLspRange(ed.range), ed.newText || ''));
}

const MAX_LSP_HEADER_BYTES = 16 * 1024;
const MAX_LSP_FRAME_BYTES = 32 * 1024 * 1024;

function mapLspCommandName(commandName) {
  return commandName === 'bqpls.applyFixAll' ? 'bqpls.fixAll' : commandName;
}

function convertLspCodeAction(item, vscodeDiags) {
  if (typeof item.command === 'string') {
    const cmdAction = new vscode.CodeAction(item.title || '', vscode.CodeActionKind.Source);
    cmdAction.command = {
      title: item.title || '',
      command: mapLspCommandName(item.command),
      arguments: Array.isArray(item.arguments) ? item.arguments : []
    };
    return cmdAction;
  }
  const kind = item.kind ? vscode.CodeActionKind.Empty.append(item.kind) : vscode.CodeActionKind.QuickFix;
  const action = new vscode.CodeAction(item.title || '', kind);
  if (item.isPreferred) {
    action.isPreferred = true;
  }
  if (Array.isArray(item.diagnostics) && item.diagnostics.length > 0) {
    const wanted = new Set(item.diagnostics.map((d) => JSON.stringify(d)));
    action.diagnostics = vscodeDiags.filter((vd) => wanted.has(JSON.stringify(rawDiagnostics.get(vd))));
  }
  if (item.edit) {
    action.edit = toWorkspaceEdit(item.edit);
  }
  if (item.command && typeof item.command.command === 'string') {
    action.command = {
      title: item.command.title || item.title || '',
      command: mapLspCommandName(item.command.command),
      arguments: Array.isArray(item.command.arguments) ? item.command.arguments : []
    };
  } else if (!item.edit) {
    rawCodeActions.set(action, item);
  }
  return action;
}

function mapCompletionKind(kind) {
  if (typeof kind !== 'number' || kind < 1) {
    return vscode.CompletionItemKind.Text;
  }
  return kind - 1;
}

function mapSymbolKind(kind) {
  if (typeof kind !== 'number' || kind < 1) {
    return vscode.SymbolKind.Variable;
  }
  return kind - 1;
}

function mapMarkupContent(contents) {
  if (!contents) {
    return '';
  }
  if (typeof contents === 'string') {
    return contents;
  }
  if (typeof contents.value === 'string') {
    if (contents.kind === 'markdown') {
      const md = new vscode.MarkdownString(contents.value);
      md.isTrusted = false;
      return md;
    }
    return contents.value;
  }
  return String(contents);
}

function mapDocumentSymbol(sym) {
  const ds = new vscode.DocumentSymbol(
    sym.name || '',
    sym.detail || '',
    mapSymbolKind(sym.kind),
    fromLspRange(sym.range),
    fromLspRange(sym.selectionRange || sym.range)
  );
  if (Array.isArray(sym.children) && sym.children.length > 0) {
    ds.children = sym.children.map(mapDocumentSymbol);
  }
  return ds;
}

function resolveBqplsBinary() {
  const cfg = vscode.workspace.getConfiguration('bqpls');
  const configured = (cfg.get('path') || '').trim();
  if (configured.length > 0) {
    return configured;
  }
  if (DEFAULT_BQPLS_PATH && DEFAULT_BQPLS_PATH !== '__BQPLS_' + 'BIN_PATH__' && fs.existsSync(DEFAULT_BQPLS_PATH)) {
    return DEFAULT_BQPLS_PATH;
  }
  return 'bqpls';
}

function getTraceLevel() {
  const cfg = vscode.workspace.getConfiguration('bqpls');
  return cfg.get('trace.server') || 'off';
}

const LSP_SETTING_KEYS = [
  'defaultProject',
  'defaultDataset',
  'schemaDirs',
  'bigqueryApiEnabled',
  'gcloudPath',
  'cacheDir',
  'cacheTtlSeconds',
  'projectCacheTtlSeconds',
  'semanticRecheckAfterSeconds',
  'externalInformationSchemaColumnsId',
  'externalInformationSchemaColumnsPartition',
  'diagnosticsEnabled',
  'requirePartitionFilterSeverity',
  'missingPartitionFilterSeverity',
  'clusteringFilterSeverity',
  'costEstimationEnabled',
  'costCodeLensEnabled',
  'costStatusBarEnabled',
  'costHoverEnabled',
  'costDiagnosticSeverity',
  'costWarningThresholdBytes',
  'costWarningThresholdUsd',
  'costPricePerTibUsd',
  'costCurrencySymbol',
  'costDryRunDebounceMs'
];

function isExplicitlyConfigured(inspected) {
  if (!inspected) {
    return false;
  }
  return (
    inspected.workspaceFolderLanguageValue !== undefined ||
    inspected.workspaceLanguageValue !== undefined ||
    inspected.globalLanguageValue !== undefined ||
    inspected.workspaceFolderValue !== undefined ||
    inspected.workspaceValue !== undefined ||
    inspected.globalValue !== undefined
  );
}

function hasWorkspaceOverride(inspected) {
  if (!inspected) {
    return false;
  }
  return (
    inspected.workspaceFolderLanguageValue !== undefined ||
    inspected.workspaceLanguageValue !== undefined ||
    inspected.workspaceFolderValue !== undefined ||
    inspected.workspaceValue !== undefined
  );
}

function mergeProjectTtlScope(dst, rawObj) {
  if (!rawObj || typeof rawObj !== 'object' || Array.isArray(rawObj)) {
    return false;
  }
  let added = false;
  for (const [rawKey, val] of Object.entries(rawObj)) {
    const key = String(rawKey || '').trim().toLowerCase();
    if (!key || typeof val !== 'number' || !Number.isFinite(val) || val < 0) {
      continue;
    }
    const ttl = Math.trunc(val);
    if (!Object.prototype.hasOwnProperty.call(dst, key) || ttl > dst[key]) {
      dst[key] = ttl;
    }
    added = true;
  }
  return added;
}

function readMergedProjectCacheTtls(inspected) {
  if (!inspected) {
    return null;
  }
  const merged = {};
  let hasAny = false;
  const scopes = [
    inspected.globalValue,
    inspected.globalLanguageValue,
    inspected.workspaceValue,
    inspected.workspaceLanguageValue,
    inspected.workspaceFolderValue,
    inspected.workspaceFolderLanguageValue
  ];
  for (const scopeVal of scopes) {
    if (mergeProjectTtlScope(merged, scopeVal)) {
      hasAny = true;
    }
  }
  return hasAny ? merged : null;
}

const LINT_SERVER_SETTING_KEYS = [
  'enabled',
  'select',
  'extendSelect',
  'ignore',
  'extendIgnore',
  'fixable',
  'unfixable',
  'severity'
];

function isConfigFileName(fileName) {
  if (!fileName) {
    return false;
  }
  const base = path.basename(fileName);
  if (base !== 'config.toml') {
    return false;
  }
  const parent = path.basename(path.dirname(fileName));
  return parent === '.bqlang' || parent === 'bqlang';
}

function readLintSettings(cfg) {
  const lint = {};
  let hasAny = false;
  for (const key of LINT_SERVER_SETTING_KEYS) {
    const fullKey = `lint.${key}`;
    const inspected = cfg.inspect(fullKey);
    if (!isExplicitlyConfigured(inspected)) {
      continue;
    }
    const val = cfg.get(fullKey);
    if (val === undefined || val === null) {
      continue;
    }
    lint[key] = val;
    hasAny = true;
  }
  return hasAny ? lint : null;
}

function readLspSettings() {
  const cfg = vscode.workspace.getConfiguration('bqpls');
  const settings = {};
  for (const key of LSP_SETTING_KEYS) {
    const inspected = cfg.inspect(key);
    if (!isExplicitlyConfigured(inspected)) {
      continue;
    }
    if (key === 'projectCacheTtlSeconds') {
      const mergedTtls = readMergedProjectCacheTtls(inspected);
      if (mergedTtls) {
        settings[key] = mergedTtls;
      }
      continue;
    }
    const val = cfg.get(key);
    if (val === undefined || val === null) {
      continue;
    }
    const workspaceOverride = hasWorkspaceOverride(inspected);
    if (typeof val === 'string' && val.trim() === '' && !workspaceOverride) {
      continue;
    }
    if (Array.isArray(val) && val.length === 0 && !workspaceOverride) {
      continue;
    }
    settings[key] = val;
  }
  const lintSettings = readLintSettings(cfg);
  if (lintSettings) {
    settings.lint = lintSettings;
  }
  return settings;
}

class BqplsClient {
  constructor(output, diagnostics, semanticRefreshEmitter, codeLensRefreshEmitter, onQueryCost) {
    this.output = output;
    this.diagnostics = diagnostics;
    this.semanticRefreshEmitter = semanticRefreshEmitter;
    this.codeLensRefreshEmitter = codeLensRefreshEmitter;
    this.onQueryCost = onQueryCost;
    this.proc = null;
    this.maxHeaderBytes = MAX_LSP_HEADER_BYTES;
    this.maxFrameBytes = MAX_LSP_FRAME_BYTES;
    this._chunks = [];
    this._bufferedBytes = 0;
    this._expectedLength = null;
    this.nextId = 1;
    this.pending = new Map();
    this.resultIds = new Map();
    this.openDocs = new Set();
    this.docVersions = new Map();
    this.initialized = false;
    this.startPromise = null;
    this.disposed = false;
  }

  trace(level, message) {
    const current = getTraceLevel();
    if (current === 'off') {
      return;
    }
    if (level === 'verbose' && current !== 'verbose') {
      return;
    }
    this.output.appendLine(`[trace] ${message}`);
  }

  async ensureStarted() {
    if (this.disposed) {
      throw new Error('bqpls client disposed');
    }
    if (this.initialized && this.proc) {
      return;
    }
    if (this.startPromise) {
      return this.startPromise;
    }
    this.startPromise = this._start().finally(() => {
      this.startPromise = null;
    });
    return this.startPromise;
  }

  async _start() {
    const bin = resolveBqplsBinary();
    const folders = vscode.workspace.workspaceFolders || [];
    const cwd = folders.length > 0 ? folders[0].uri.fsPath : undefined;

    this.output.appendLine(`Starting ${bin} serve`);
    const proc = cp.spawn(bin, ['serve'], {
      cwd,
      stdio: ['pipe', 'pipe', 'pipe']
    });
    this.proc = proc;
    this._resetReadBuffer();
    this.initialized = false;

    proc.stdout.on('data', (chunk) => {
      if (this.proc !== proc) {
        return;
      }
      this._onStdoutData(chunk);
    });
    proc.stderr.on('data', (chunk) => {
      if (this.proc !== proc) {
        return;
      }
      const text = chunk.toString('utf8').trimEnd();
      if (text) {
        this.output.appendLine(`[stderr] ${text}`);
      }
    });
    proc.on('error', (err) => {
      if (this.proc !== proc) {
        return;
      }
      this.output.appendLine(`bqpls process error: ${err.message}`);
      this._rejectAllPending(err);
      this.proc = null;
      this._resetReadBuffer();
      this.initialized = false;
      this.openDocs.clear();
      this.docVersions.clear();
      this.resultIds.clear();
    });
    proc.on('exit', (code, signal) => {
      if (this.proc !== proc) {
        return;
      }
      this.output.appendLine(`bqpls exited (code=${code}, signal=${signal})`);
      this._rejectAllPending(new Error(`bqpls exited (${code})`));
      this.proc = null;
      this._resetReadBuffer();
      this.initialized = false;
      this.openDocs.clear();
      this.docVersions.clear();
      this.resultIds.clear();
    });

    const workspaceFolders = folders.map((f) => ({
      uri: f.uri.toString(),
      name: f.name
    }));

    const clientVersion =
      EXTENSION_VERSION && EXTENSION_VERSION !== '__BQPLS_' + 'VERSION__'
        ? EXTENSION_VERSION
        : '0.1.0';

    const initParams = {
      processId: process.pid,
      clientInfo: {
        name: 'vscode-bqlang',
        version: clientVersion
      },
      rootUri: folders.length > 0 ? folders[0].uri.toString() : null,
      workspaceFolders,
      initializationOptions: readLspSettings(),
      capabilities: {
        workspace: {
          applyEdit: true,
          workspaceEdit: {
            documentChanges: true
          },
          semanticTokens: {
            refreshSupport: true
          },
          codeLens: {
            refreshSupport: true
          }
        },
        textDocument: {
          synchronization: {
            dynamicRegistration: false,
            didSave: true
          },
          hover: {
            contentFormat: ['markdown', 'plaintext']
          },
          signatureHelp: {
            signatureInformation: {
              documentationFormat: ['markdown', 'plaintext'],
              parameterInformation: {
                labelOffsetSupport: true
              },
              activeParameterSupport: true
            },
            contextSupport: true
          },
          completion: {
            completionItem: {
              documentationFormat: ['markdown', 'plaintext'],
              labelDetailsSupport: true,
              snippetSupport: false
            }
          },
          definition: {},
          documentSymbol: {
            hierarchicalDocumentSymbolSupport: true
          },
          formatting: {},
          semanticTokens: {
            requests: {
              range: true,
              full: {
                delta: true
              }
            },
            tokenTypes: TOKEN_TYPES,
            tokenModifiers: TOKEN_MODIFIERS,
            formats: ['relative']
          },
          publishDiagnostics: {
            tagSupport: {
              valueSet: [1, 2]
            },
            versionSupport: true,
            codeDescriptionSupport: true,
            dataSupport: true
          },
          codeAction: {
            codeActionLiteralSupport: {
              codeActionKind: {
                valueSet: ['quickfix', 'source', 'source.fixAll', 'source.fixAll.bqpls']
              }
            },
            isPreferredSupport: true,
            dataSupport: true,
            resolveSupport: {
              properties: ['edit']
            }
          }
        }
      }
    };

    await this._sendRequestRaw('initialize', initParams);
    if (this.proc !== proc) {
      return;
    }
    this.initialized = true;
    this.sendNotification('initialized', {});

    for (const doc of vscode.workspace.textDocuments) {
      if (doc.languageId === LANGUAGE_ID) {
        this.didOpen(doc);
      }
    }
  }

  _rejectAllPending(err) {
    for (const [, entry] of this.pending) {
      entry.reject(err);
    }
    this.pending.clear();
  }

  _writeFrame(payload) {
    if (!this.proc || !this.proc.stdin || this.proc.stdin.destroyed) {
      return false;
    }
    const body = JSON.stringify(payload);
    const bodyBuf = Buffer.from(body, 'utf8');
    const headerBuf = Buffer.from(`Content-Length: ${bodyBuf.length}\r\n\r\n`, 'ascii');
    this.trace('verbose', `-> ${body}`);
    this.proc.stdin.write(Buffer.concat([headerBuf, bodyBuf]));
    return true;
  }

  _resetReadBuffer() {
    this._chunks = [];
    this._bufferedBytes = 0;
    this._expectedLength = null;
  }

  _handleFramingError(reason) {
    this.output.appendLine(`bqpls LSP framing error (${reason}); resetting connection`);
    this._resetReadBuffer();
    const proc = this.proc;
    this.proc = null;
    this.initialized = false;
    this.openDocs.clear();
    this.docVersions.clear();
    this.resultIds.clear();
    this._rejectAllPending(new Error(`bqpls LSP framing error: ${reason}`));
    if (proc && !proc.killed) {
      try {
        proc.kill();
      } catch (_err) {
        // Ignore kill errors during framing reset.
      }
    }
  }

  _parseContentLength(headerStr) {
    const lines = headerStr.split('\r\n');
    let contentLength = null;
    for (const line of lines) {
      if (!/^[A-Za-z0-9-]+:\s*/.test(line)) {
        return null;
      }
      const match = /^content-length:\s*(\d+)\s*$/im.exec(line);
      if (match) {
        if (contentLength !== null) {
          return null;
        }
        const parsed = Number.parseInt(match[1], 10);
        if (!Number.isSafeInteger(parsed) || parsed < 0) {
          return null;
        }
        contentLength = parsed;
      }
    }
    return contentLength;
  }

  _onStdoutData(chunk) {
    const bufChunk = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
    if (bufChunk.length === 0) {
      return;
    }
    const maxBufferBytes = this.maxFrameBytes + this.maxHeaderBytes;
    if (this._bufferedBytes + bufChunk.length > maxBufferBytes) {
      this._handleFramingError(`incoming buffer exceeds ${maxBufferBytes} byte limit`);
      return;
    }
    this._chunks.push(bufChunk);
    this._bufferedBytes += bufChunk.length;

    const activeProc = this.proc;
    while (this._bufferedBytes > 0) {
      if (activeProc && this.proc !== activeProc) {
        return;
      }
      if (this._expectedLength === null) {
        const combined =
          this._chunks.length === 1 ? this._chunks[0] : Buffer.concat(this._chunks, this._bufferedBytes);
        this._chunks = [combined];
        const headerEnd = combined.indexOf('\r\n\r\n');
        if (headerEnd < 0) {
          if (combined.length > this.maxHeaderBytes) {
            this._handleFramingError(`LSP header exceeds ${this.maxHeaderBytes} byte limit`);
          }
          return;
        }
        if (headerEnd > this.maxHeaderBytes) {
          this._handleFramingError(`LSP header exceeds ${this.maxHeaderBytes} byte limit`);
          return;
        }
        const headerStr = combined.subarray(0, headerEnd).toString('ascii');
        const contentLength = this._parseContentLength(headerStr);
        if (contentLength === null) {
          this._handleFramingError(`invalid LSP header: ${headerStr}`);
          return;
        }
        if (contentLength > this.maxFrameBytes) {
          this._handleFramingError(`Content-Length ${contentLength} exceeds ${this.maxFrameBytes} byte limit`);
          return;
        }
        const rest = combined.subarray(headerEnd + 4);
        this._chunks = rest.length > 0 ? [rest] : [];
        this._bufferedBytes = rest.length;
        this._expectedLength = contentLength;
      }

      if (this._bufferedBytes < this._expectedLength) {
        return;
      }

      const full =
        this._chunks.length === 1 ? this._chunks[0] : Buffer.concat(this._chunks, this._bufferedBytes);
      const bodyLen = this._expectedLength;
      const bodyStr = full.subarray(0, bodyLen).toString('utf8');
      let rem = full.subarray(bodyLen);
      if (rem.length > 0 && full.length - rem.length >= 65536) {
        rem = Buffer.from(rem);
      }
      this._chunks = rem.length > 0 ? [rem] : [];
      this._bufferedBytes = rem.length;
      this._expectedLength = null;

      this.trace('verbose', `<- ${bodyStr}`);
      try {
        const msg = JSON.parse(bodyStr);
        this._handleMessage(msg);
      } catch (err) {
        this.output.appendLine(`Failed to parse LSP message: ${err.message}`);
      }
    }
  }

  _handleMessage(msg) {
    if (!msg || typeof msg !== 'object') {
      return;
    }
    const hasId = Object.prototype.hasOwnProperty.call(msg, 'id') && msg.id !== null && msg.id !== undefined;
    if (hasId && !msg.method) {
      const entry = this.pending.get(msg.id);
      if (!entry) {
        return;
      }
      this.pending.delete(msg.id);
      if (msg.error) {
        const e = new Error(msg.error.message || 'LSP error');
        e.code = msg.error.code;
        entry.reject(e);
      } else {
        entry.resolve(msg.result);
      }
      return;
    }
    if (hasId && msg.method) {
      this._handleServerRequest(msg);
      return;
    }
    if (msg.method) {
      this._handleNotification(msg);
    }
  }

  _handleServerRequest(msg) {
    this.trace('messages', `<- request ${msg.method} (id=${msg.id})`);
    if (msg.method === 'workspace/semanticTokens/refresh') {
      this.semanticRefreshEmitter.fire();
      this._writeFrame({ jsonrpc: '2.0', id: msg.id, result: null });
      return;
    }
    if (msg.method === 'workspace/codeLens/refresh') {
      if (this.codeLensRefreshEmitter) {
        this.codeLensRefreshEmitter.fire();
      }
      this._writeFrame({ jsonrpc: '2.0', id: msg.id, result: null });
      return;
    }
    if (msg.method === 'workspace/applyEdit') {
      const params = msg.params || {};
      Promise.resolve(vscode.workspace.applyEdit(toWorkspaceEdit(params.edit)))
        .then((applied) => {
          this._writeFrame({ jsonrpc: '2.0', id: msg.id, result: { applied: Boolean(applied) } });
        })
        .catch((err) => {
          this._writeFrame({
            jsonrpc: '2.0',
            id: msg.id,
            result: { applied: false, failureReason: String(err && err.message ? err.message : err) }
          });
        });
      return;
    }
    this._writeFrame({
      jsonrpc: '2.0',
      id: msg.id,
      error: { code: -32601, message: `Method not found: ${msg.method}` }
    });
  }

  _handleNotification(msg) {
    this.trace('messages', `<- notification ${msg.method}`);
    if (msg.method === 'bqpls/queryCost' && msg.params) {
      const uriStr = msg.params.uri;
      if (!uriStr || !this.openDocs.has(uriStr)) {
        return;
      }
      const syncedVersion = this.docVersions.get(uriStr);
      if (
        Number.isInteger(msg.params.version) &&
        msg.params.version > 0 &&
        Number.isInteger(syncedVersion) &&
        msg.params.version < syncedVersion
      ) {
        return;
      }
      if (typeof this.onQueryCost === 'function') {
        this.onQueryCost(msg.params);
      }
      return;
    }
    if (msg.method === 'textDocument/publishDiagnostics' && msg.params) {
      const uriStr = msg.params.uri;
      if (!uriStr || !this.openDocs.has(uriStr)) {
        return;
      }
      const syncedVersion = this.docVersions.get(uriStr);
      if (
        Number.isInteger(msg.params.version) &&
        Number.isInteger(syncedVersion) &&
        msg.params.version < syncedVersion
      ) {
        return;
      }
      const uri = vscode.Uri.parse(uriStr);
      const list = Array.isArray(msg.params.diagnostics) ? msg.params.diagnostics : [];
      this.diagnostics.set(uri, list.map(convertLspDiagnostic));
    }
  }

  _sendRequestRaw(method, params, token) {
    const id = this.nextId++;
    this.trace('messages', `-> request ${method} (id=${id})`);
    return new Promise((resolve, reject) => {
      let cancelSub = null;
      const cleanup = () => {
        if (cancelSub) {
          cancelSub.dispose();
          cancelSub = null;
        }
      };
      this.pending.set(id, {
        resolve: (val) => {
          cleanup();
          resolve(val);
        },
        reject: (err) => {
          cleanup();
          reject(err);
        }
      });
      if (token) {
        if (token.isCancellationRequested) {
          this.pending.delete(id);
          cleanup();
          reject(new vscode.CancellationError());
          return;
        }
        cancelSub = token.onCancellationRequested(() => {
          this.sendNotification('$/cancelRequest', { id });
        });
      }
      if (!this._writeFrame({ jsonrpc: '2.0', id, method, params })) {
        this.pending.delete(id);
        cleanup();
        reject(new Error('Failed to write LSP request to bqpls'));
      }
    });
  }

  async sendRequest(method, params, token) {
    await this.ensureStarted();
    return this._sendRequestRaw(method, params, token);
  }

  sendNotification(method, params) {
    if (!this.proc || !this.initialized) {
      return;
    }
    this.trace('messages', `-> notification ${method}`);
    this._writeFrame({ jsonrpc: '2.0', method, params });
  }

  async ensureDocumentOpen(doc) {
    await this.ensureStarted();
    const uri = doc.uri.toString();
    if (!this.openDocs.has(uri)) {
      this.didOpen(doc);
    }
  }

  didOpen(doc) {
    if (!this.proc || !this.initialized || doc.isClosed) {
      return;
    }
    const uri = doc.uri.toString();
    if (this.openDocs.has(uri)) {
      return;
    }
    this.openDocs.add(uri);
    this.docVersions.set(uri, doc.version);
    this.sendNotification('textDocument/didOpen', {
      textDocument: {
        uri,
        languageId: doc.languageId,
        version: doc.version,
        text: doc.getText()
      }
    });
  }

  didChange(event, eventVersion) {
    if (!this.proc || !this.initialized) {
      return;
    }
    if (!event || !event.document || event.document.isClosed) {
      return;
    }
    if (!event.contentChanges || event.contentChanges.length === 0) {
      return;
    }
    const uri = event.document.uri.toString();
    if (!this.openDocs.has(uri)) {
      this.didOpen(event.document);
      return;
    }
    const version = Number.isInteger(eventVersion) ? eventVersion : event.document.version;
    const syncedVersion = this.docVersions.get(uri);
    if (Number.isInteger(syncedVersion) && Number.isInteger(version) && version <= syncedVersion) {
      return;
    }
    this.docVersions.set(uri, version);
    this.sendNotification('textDocument/didChange', {
      textDocument: {
        uri,
        version
      },
      contentChanges: event.contentChanges.map((ch) => ({
        range: toLspRange(ch.range),
        rangeLength: ch.rangeLength,
        text: ch.text
      }))
    });
  }

  didSave(doc) {
    this.sendNotification('textDocument/didSave', {
      textDocument: {
        uri: doc.uri.toString()
      }
    });
  }

  didClose(doc) {
    const uri = doc.uri.toString();
    this.openDocs.delete(uri);
    this.docVersions.delete(uri);
    this.resultIds.delete(uri);
    this.diagnostics.delete(doc.uri);
    this.sendNotification('textDocument/didClose', {
      textDocument: {
        uri
      }
    });
  }

  async stop() {
    const proc = this.proc;
    if (!proc) {
      return;
    }
    const hasExited = () =>
      (proc.exitCode !== null && proc.exitCode !== undefined) ||
      (proc.signalCode !== null && proc.signalCode !== undefined);
    const exitPromise = hasExited()
      ? Promise.resolve()
      : new Promise((resolve) => {
          proc.once('exit', () => resolve());
          proc.once('error', () => resolve());
        });

    if (this.initialized) {
      let shutdownTimer = null;
      try {
        await Promise.race([
          this._sendRequestRaw('shutdown', null),
          new Promise((resolve) => {
            shutdownTimer = setTimeout(resolve, 1500);
          })
        ]);
        this.sendNotification('exit', null);
      } catch (_err) {
        // Ignore shutdown errors on teardown.
      } finally {
        if (shutdownTimer !== null) {
          clearTimeout(shutdownTimer);
        }
      }
    }

    if (this.proc === proc) {
      this.proc = null;
    }
    this._resetReadBuffer();
    this.initialized = false;
    this.openDocs.clear();
    this.docVersions.clear();
    this.resultIds.clear();
    this._rejectAllPending(new Error('bqpls stopped'));

    if (!hasExited()) {
      let killTimer = null;
      let hardTimer = null;
      try {
        await Promise.race([
          exitPromise,
          new Promise((resolve) => {
            killTimer = setTimeout(() => {
              if (!hasExited() && !proc.killed) {
                try {
                  proc.kill();
                } catch (_err) {
                  // Ignore kill errors.
                }
              }
              hardTimer = setTimeout(resolve, 300);
            }, 300);
          })
        ]);
      } finally {
        if (killTimer !== null) {
          clearTimeout(killTimer);
        }
        if (hardTimer !== null) {
          clearTimeout(hardTimer);
        }
      }
    }
  }

  async restart() {
    await this.stop();
    await this.ensureStarted();
  }

  async dispose() {
    this.disposed = true;
    await this.stop();
  }
}

function normalizeCurrencySymbol(raw) {
  if (typeof raw !== 'string') {
    return '$';
  }
  const trimmed = raw.trim();
  if (!trimmed || /[\x00-\x1f\x7f]/.test(trimmed)) {
    return '$';
  }
  return trimmed;
}

function inferSymbolFromFormattedCost(formatted) {
  if (typeof formatted !== 'string') {
    return '';
  }
  const m = /^<?([^0-9\s]+)\d/.exec(formatted.trim());
  return m ? normalizeCurrencySymbol(m[1]) : '';
}

function getEffectiveCurrencySymbol(resource, cost, activeStmt) {
  const cfg = vscode.workspace && typeof vscode.workspace.getConfiguration === 'function'
    ? vscode.workspace.getConfiguration('bqpls', resource)
    : null;
  const raw = cfg && typeof cfg.get === 'function' ? cfg.get('costCurrencySymbol') : undefined;
  const inspected = cfg && typeof cfg.inspect === 'function' ? cfg.inspect('costCurrencySymbol') : undefined;
  if (typeof raw === 'string' && raw.trim() !== '') {
    const normalized = normalizeCurrencySymbol(raw);
    if (normalized !== '$' || isExplicitlyConfigured(inspected)) {
      return normalized;
    }
  }
  const inferred =
    inferSymbolFromFormattedCost(activeStmt && activeStmt.formattedCost) ||
    inferSymbolFromFormattedCost(cost && cost.formattedCost);
  if (inferred) {
    return inferred;
  }
  return '$';
}

function formatPreciseUsd(usd, currencySymbol) {
  const sym =
    currencySymbol !== undefined
      ? normalizeCurrencySymbol(currencySymbol)
      : getEffectiveCurrencySymbol();
  if (typeof usd !== 'number' || !Number.isFinite(usd) || usd <= 0) {
    return `${sym}0.00`;
  }
  if (usd < 0.01) {
    return `${sym}${usd.toFixed(4)}`;
  }
  return `${sym}${usd.toFixed(2)}`;
}

function findStatementAtLine(statements, line) {
  if (!Array.isArray(statements) || statements.length === 0) {
    return null;
  }
  for (const st of statements) {
    if (st && st.range && st.range.start && st.range.end) {
      if (line >= st.range.start.line && line <= st.range.end.line) {
        return st;
      }
    }
  }
  return null;
}

function buildCostErrorTooltip(cost) {
  const md = new vscode.MarkdownString();
  md.isTrusted = false;
  const isDryRunOnly =
    Array.isArray(cost.errors) &&
    cost.errors.length > 0 &&
    cost.errors.every((e) => e && e.source === 'dry_run');
  md.appendMarkdown(isDryRunOnly ? '**BigQuery Dry Run Error**\n\n' : '**Invalid SQL**\n\n');
  const list = Array.isArray(cost.errors) ? cost.errors : [];
  if (list.length > 0) {
    const shown = list.slice(0, 5);
    for (const item of shown) {
      if (!item || !item.message) {
        continue;
      }
      const loc = item.line > 0 ? `Line ${item.line}: ` : '';
      md.appendMarkdown('- ');
      md.appendText(`${loc}${item.message}`);
      md.appendMarkdown('\n');
    }
    if (list.length > shown.length) {
      md.appendMarkdown(`\n…and ${list.length - shown.length} more error(s).\n`);
    }
  } else if (cost.errorMessage) {
    md.appendText(String(cost.errorMessage));
    md.appendMarkdown('\n');
  }
  md.appendMarkdown(
    isDryRunOnly ? '\nClick to retry BigQuery dry run.' : '\nClick to open the Problems panel.'
  );
  return md;
}

function hasDisplayableCost(cost) {
  if (!cost || !cost.enabled) {
    return false;
  }
  if (typeof cost.status === 'string' && cost.status.length > 0) {
    return true;
  }
  return Array.isArray(cost.statements) && cost.statements.length > 0;
}

function buildCostTooltip(cost, activeStmt) {
  if (cost.status === 'error') {
    return buildCostErrorTooltip(cost);
  }
  if (cost.status === 'pending') {
    const md = new vscode.MarkdownString('**BigQuery Dry Run**\n\nEstimating query bytes processed…');
    md.isTrusted = false;
    return md;
  }
  if (cost.status === 'unavailable') {
    const md = new vscode.MarkdownString();
    md.isTrusted = false;
    md.appendMarkdown('**Estimated Query Cost Unavailable**\n\n');
    if (cost.errorMessage) {
      md.appendText(String(cost.errorMessage));
      md.appendMarkdown('\n\n');
    }
    md.appendMarkdown('Click to retry BigQuery dry run.');
    return md;
  }
  const md = new vscode.MarkdownString();
  md.isTrusted = false;
  const sourceLabel = cost.partial
    ? 'Partial estimate, some table sizes are unavailable'
    : cost.source === 'dry_run' ? 'BigQuery Dry Run' : 'Offline table-size upper bound';
  md.appendMarkdown(`**Estimated Query Cost** (${sourceLabel})\n\n`);
  const resource =
    cost && cost.uri && vscode.Uri && typeof vscode.Uri.parse === 'function'
      ? vscode.Uri.parse(cost.uri)
      : undefined;
  const currencySymbol = getEffectiveCurrencySymbol(resource, cost, activeStmt);
  if (activeStmt && cost.statements.length > 1) {
    md.appendMarkdown(
      `Active statement: **${activeStmt.formattedBytes}** (${formatPreciseUsd(activeStmt.estimatedCostUsd, currencySymbol)})\n\n`
    );
    const totalLabel = cost.partial ? 'Known subtotal' : `Document total (${cost.statements.length} statements)`;
    md.appendMarkdown(
      `${totalLabel}: **${cost.formattedBytes}** (${formatPreciseUsd(cost.totalEstimatedCostUsd, currencySymbol)})\n\n`
    );
  } else {
    md.appendMarkdown(
      `Scan: **${cost.formattedBytes}** (${formatPreciseUsd(cost.totalEstimatedCostUsd, currencySymbol)})\n\n`
    );
  }
  if (cost.exceedsThreshold) {
    md.appendMarkdown(`Warning: estimated scan exceeds configured threshold.\n\n`);
  }
  md.appendMarkdown(`Click to refresh estimated cost.`);
  return md;
}

let activeClient = null;

function activate(context) {
  const output = vscode.window.createOutputChannel('bqpls');
  const diagnostics = vscode.languages.createDiagnosticCollection(LANGUAGE_ID);
  const semanticRefreshEmitter = new vscode.EventEmitter();
  const codeLensRefreshEmitter = new vscode.EventEmitter();
  const costStatusBar = vscode.window.createStatusBarItem(vscode.StatusBarAlignment.Right, 100);
  costStatusBar.command = 'bqpls.refreshCost';
  const costByUri = new Map();

  const updateCostStatusBar = (editor) => {
    const active = editor || vscode.window.activeTextEditor;
    if (!active || !active.document || active.document.languageId !== LANGUAGE_ID) {
      costStatusBar.hide();
      return;
    }
    const cost = costByUri.get(active.document.uri.toString());
    if (!hasDisplayableCost(cost)) {
      costStatusBar.hide();
      return;
    }
    if (cost.status === 'error') {
      const hasLocalErr =
        Array.isArray(cost.errors) &&
        cost.errors.some((e) => e && (e.source === 'syntax' || e.source === 'semantic'));
      costStatusBar.text = `$(error) ${cost.summary || 'Invalid SQL'}`;
      costStatusBar.backgroundColor = new vscode.ThemeColor('statusBarItem.errorBackground');
      costStatusBar.command = hasLocalErr ? 'workbench.actions.view.problems' : 'bqpls.refreshCost';
      costStatusBar.tooltip = buildCostTooltip(cost, null);
      costStatusBar.show();
      return;
    }
    if (cost.status === 'pending') {
      costStatusBar.text = `$(sync~spin) ${cost.summary || 'Estimating...'}`;
      costStatusBar.backgroundColor = undefined;
      costStatusBar.command = 'bqpls.refreshCost';
      costStatusBar.tooltip = buildCostTooltip(cost, null);
      costStatusBar.show();
      return;
    }
    if (cost.status === 'unavailable') {
      costStatusBar.text = `$(info) ${cost.summary || 'Cost unavailable'}`;
      costStatusBar.backgroundColor = new vscode.ThemeColor('statusBarItem.warningBackground');
      costStatusBar.command = 'bqpls.refreshCost';
      costStatusBar.tooltip = buildCostTooltip(cost, null);
      costStatusBar.show();
      return;
    }
    const stmts = Array.isArray(cost.statements) ? cost.statements : [];
    const cursorLine = active.selection ? active.selection.active.line : 0;
    const activeStmt = stmts.length > 1 ? findStatementAtLine(stmts, cursorLine) : null;
    const displayLabel = activeStmt ? activeStmt.label : cost.summary;
    const warn = activeStmt ? Boolean(activeStmt.exceedsThreshold) : Boolean(cost.exceedsThreshold);
    const cleanLabel = String(displayLabel || '').replace(/^⚠\s*/, '');
    costStatusBar.text = `${warn ? '$(warning)' : '$(database)'} ${cleanLabel}`;
    costStatusBar.backgroundColor = warn
      ? new vscode.ThemeColor('statusBarItem.warningBackground')
      : undefined;
    costStatusBar.command = 'bqpls.refreshCost';
    costStatusBar.tooltip = buildCostTooltip(cost, activeStmt);
    costStatusBar.show();
  };

  const client = new BqplsClient(
    output,
    diagnostics,
    semanticRefreshEmitter,
    codeLensRefreshEmitter,
    (params) => {
      if (!params || !params.uri) {
        return;
      }
      if (!hasDisplayableCost(params)) {
        costByUri.delete(params.uri);
      } else {
        costByUri.set(params.uri, params);
      }
      updateCostStatusBar();
    }
  );
  activeClient = client;

  context.subscriptions.push(output, diagnostics, semanticRefreshEmitter, codeLensRefreshEmitter, costStatusBar);

  const selector = { language: LANGUAGE_ID };

  context.subscriptions.push(
    vscode.languages.registerDocumentSemanticTokensProvider(
      selector,
      {
        onDidChangeSemanticTokens: semanticRefreshEmitter.event,
        async provideDocumentSemanticTokens(document, token) {
          await client.ensureDocumentOpen(document);
          const uri = document.uri.toString();
          const res = await client.sendRequest(
            'textDocument/semanticTokens/full',
            { textDocument: { uri } },
            token
          );
          if (!res) {
            return new vscode.SemanticTokens(new Uint32Array(0));
          }
          if (res.resultId) {
            client.resultIds.set(uri, res.resultId);
          }
          return new vscode.SemanticTokens(new Uint32Array(res.data || []), res.resultId);
        },
        async provideDocumentSemanticTokensEdits(document, previousResultId, token) {
          await client.ensureDocumentOpen(document);
          const uri = document.uri.toString();
          const prevId = previousResultId || client.resultIds.get(uri) || '';
          if (!prevId) {
            const full = await client.sendRequest(
              'textDocument/semanticTokens/full',
              { textDocument: { uri } },
              token
            );
            if (!full) {
              return new vscode.SemanticTokens(new Uint32Array(0));
            }
            if (full.resultId) {
              client.resultIds.set(uri, full.resultId);
            }
            return new vscode.SemanticTokens(new Uint32Array(full.data || []), full.resultId);
          }
          const res = await client.sendRequest(
            'textDocument/semanticTokens/full/delta',
            { textDocument: { uri }, previousResultId: prevId },
            token
          );
          if (!res) {
            return new vscode.SemanticTokens(new Uint32Array(0));
          }
          if (res.resultId) {
            client.resultIds.set(uri, res.resultId);
          }
          if (Array.isArray(res.edits)) {
            const edits = res.edits.map(
              (e) =>
                new vscode.SemanticTokensEdit(
                  e.start || 0,
                  e.deleteCount || 0,
                  e.data ? new Uint32Array(e.data) : undefined
                )
            );
            return new vscode.SemanticTokensEdits(edits, res.resultId);
          }
          return new vscode.SemanticTokens(new Uint32Array(res.data || []), res.resultId);
        }
      },
      SEMANTIC_LEGEND
    )
  );

  context.subscriptions.push(
    vscode.languages.registerDocumentRangeSemanticTokensProvider(
      selector,
      {
        async provideDocumentRangeSemanticTokens(document, range, token) {
          await client.ensureDocumentOpen(document);
          const res = await client.sendRequest(
            'textDocument/semanticTokens/range',
            {
              textDocument: { uri: document.uri.toString() },
              range: toLspRange(range)
            },
            token
          );
          if (!res) {
            return new vscode.SemanticTokens(new Uint32Array(0));
          }
          return new vscode.SemanticTokens(new Uint32Array(res.data || []), res.resultId);
        }
      },
      SEMANTIC_LEGEND
    )
  );

  context.subscriptions.push(
    vscode.languages.registerHoverProvider(selector, {
      async provideHover(document, position, token) {
        await client.ensureDocumentOpen(document);
        const res = await client.sendRequest(
          'textDocument/hover',
          {
            textDocument: { uri: document.uri.toString() },
            position: toLspPosition(position)
          },
          token
        );
        if (!res || !res.contents) {
          return null;
        }
        const contents = mapMarkupContent(res.contents);
        return res.range ? new vscode.Hover(contents, fromLspRange(res.range)) : new vscode.Hover(contents);
      }
    })
  );

  context.subscriptions.push(
    vscode.languages.registerSignatureHelpProvider(
      selector,
      {
        async provideSignatureHelp(document, position, token, context) {
          await client.ensureDocumentOpen(document);
          const params = {
            textDocument: { uri: document.uri.toString() },
            position: toLspPosition(position)
          };
          if (context) {
            params.context = {
              triggerKind: Number.isInteger(context.triggerKind) ? context.triggerKind : 1,
              triggerCharacter: context.triggerCharacter,
              isRetrigger: Boolean(context.isRetrigger)
            };
          }
          const res = await client.sendRequest('textDocument/signatureHelp', params, token);
          if (!res || !Array.isArray(res.signatures) || res.signatures.length === 0) {
            return null;
          }
          const help = new vscode.SignatureHelp();
          help.activeSignature = Number.isInteger(res.activeSignature) ? res.activeSignature : 0;
          help.activeParameter = Number.isInteger(res.activeParameter) ? res.activeParameter : 0;
          help.signatures = res.signatures.map((sig) => {
            const info = new vscode.SignatureInformation(sig.label || '');
            if (sig.documentation) {
              info.documentation = mapMarkupContent(sig.documentation);
            }
            if (Array.isArray(sig.parameters)) {
              info.parameters = sig.parameters.map((p) => {
                const label = Array.isArray(p.label) && p.label.length === 2 ? [p.label[0], p.label[1]] : String(p.label || '');
                const param = new vscode.ParameterInformation(label);
                if (p.documentation) {
                  param.documentation = mapMarkupContent(p.documentation);
                }
                return param;
              });
            }
            if (Number.isInteger(sig.activeParameter)) {
              info.activeParameter = sig.activeParameter;
            }
            return info;
          });
          return help;
        }
      },
      {
        triggerCharacters: ['(', ','],
        retriggerCharacters: [',', ' ']
      }
    )
  );

  context.subscriptions.push(
    vscode.languages.registerCompletionItemProvider(
      selector,
      {
        async provideCompletionItems(document, position, token, triggerContext) {
          await client.ensureDocumentOpen(document);
          const params = {
            textDocument: { uri: document.uri.toString() },
            position: toLspPosition(position)
          };
          if (triggerContext) {
            params.context = {
              triggerKind: Number.isInteger(triggerContext.triggerKind) ? triggerContext.triggerKind + 1 : 1,
              triggerCharacter: triggerContext.triggerCharacter
            };
          }
          const res = await client.sendRequest('textDocument/completion', params, token);
          if (!res) {
            return new vscode.CompletionList([], false);
          }
          const rawItems = Array.isArray(res) ? res : res.items || [];
          const items = rawItems.map((it) => {
            const label =
              it.labelDetails && (it.labelDetails.detail || it.labelDetails.description)
                ? {
                    label: it.label,
                    detail: it.labelDetails.detail || undefined,
                    description: it.labelDetails.description || undefined
                  }
                : it.label;
            const item = new vscode.CompletionItem(label, mapCompletionKind(it.kind));
            if (it.detail) {
              item.detail = it.detail;
            }
            if (it.documentation) {
              item.documentation = mapMarkupContent(it.documentation);
            }
            if (it.sortText) {
              item.sortText = it.sortText;
            }
            if (it.filterText) {
              item.filterText = it.filterText;
            } else if (typeof label === 'object') {
              item.filterText = it.label;
            }
            if (it.textEdit && it.textEdit.range && typeof it.textEdit.newText === 'string') {
              item.range = fromLspRange(it.textEdit.range);
              item.insertText =
                it.insertTextFormat === 2
                  ? new vscode.SnippetString(it.textEdit.newText)
                  : it.textEdit.newText;
            } else if (it.insertText) {
              item.insertText =
                it.insertTextFormat === 2
                  ? new vscode.SnippetString(it.insertText)
                  : it.insertText;
            }
            return item;
          });
          return new vscode.CompletionList(items, Boolean(res.isIncomplete));
        }
      },
      '.',
      '|',
      '{',
      '%',
      '@',
      '`'
    )
  );

  if (typeof vscode.languages.registerInlineCompletionItemProvider === 'function') {
    context.subscriptions.push(
      vscode.languages.registerInlineCompletionItemProvider(selector, {
        async provideInlineCompletionItems(document, position, inlineContext, token) {
          await client.ensureDocumentOpen(document);
          const triggerKind =
            inlineContext && Number.isInteger(inlineContext.triggerKind)
              ? inlineContext.triggerKind + 1
              : 2;
          const res = await client.sendRequest(
            'textDocument/inlineCompletion',
            {
              textDocument: { uri: document.uri.toString() },
              position: toLspPosition(position),
              context: { triggerKind }
            },
            token
          );
          if (!res || !Array.isArray(res.items) || res.items.length === 0) {
            return [];
          }
          return res.items
            .filter((it) => it && typeof it.insertText === 'string' && it.insertText.length > 0)
            .map((it) => new vscode.InlineCompletionItem(it.insertText, new vscode.Range(position, position)));
        }
      })
    );
  }

  context.subscriptions.push(
    vscode.languages.registerDefinitionProvider(selector, {
      async provideDefinition(document, position, token) {
        await client.ensureDocumentOpen(document);
        const res = await client.sendRequest(
          'textDocument/definition',
          {
            textDocument: { uri: document.uri.toString() },
            position: toLspPosition(position)
          },
          token
        );
        if (!res) {
          return [];
        }
        const locs = Array.isArray(res) ? res : [res];
        return locs.map((loc) => new vscode.Location(vscode.Uri.parse(loc.uri), fromLspRange(loc.range)));
      }
    })
  );

  context.subscriptions.push(
    vscode.languages.registerDocumentSymbolProvider(selector, {
      async provideDocumentSymbols(document, token) {
        await client.ensureDocumentOpen(document);
        const res = await client.sendRequest(
          'textDocument/documentSymbol',
          { textDocument: { uri: document.uri.toString() } },
          token
        );
        if (!Array.isArray(res)) {
          return [];
        }
        return res.map(mapDocumentSymbol);
      }
    })
  );

  context.subscriptions.push(
    vscode.languages.registerCodeLensProvider(selector, {
      onDidChangeCodeLenses: codeLensRefreshEmitter.event,
      async provideCodeLenses(document, token) {
        await client.ensureDocumentOpen(document);
        const res = await client.sendRequest(
          'textDocument/codeLens',
          { textDocument: { uri: document.uri.toString() } },
          token
        );
        if (!Array.isArray(res)) {
          return [];
        }
        return res.map((lens) => {
          const range = fromLspRange(lens.range);
          if (lens.command) {
            return new vscode.CodeLens(range, {
              title: lens.command.title || '',
              command: lens.command.command || '',
              arguments: Array.isArray(lens.command.arguments) ? lens.command.arguments : []
            });
          }
          return new vscode.CodeLens(range);
        });
      }
    })
  );

  context.subscriptions.push(
    vscode.commands.registerCommand('bqpls.refreshCost', async (targetUri) => {
      let uriStr = typeof targetUri === 'string' && targetUri ? targetUri : '';
      if (!uriStr && vscode.window.activeTextEditor && vscode.window.activeTextEditor.document.languageId === LANGUAGE_ID) {
        await client.ensureDocumentOpen(vscode.window.activeTextEditor.document);
        uriStr = vscode.window.activeTextEditor.document.uri.toString();
      }
      if (!uriStr) {
        return;
      }
      try {
        const res = await client.sendRequest('bqpls/refreshCost', {
          textDocument: { uri: uriStr }
        });
        if (res && res.uri) {
          if (client.openDocs.has(res.uri) && hasDisplayableCost(res)) {
            costByUri.set(res.uri, res);
          } else {
            costByUri.delete(res.uri);
          }
          updateCostStatusBar();
        }
        codeLensRefreshEmitter.fire();
      } catch (err) {
        output.appendLine(`Failed to refresh query cost: ${err.message}`);
      }
    })
  );

  context.subscriptions.push(
    vscode.window.onDidChangeActiveTextEditor((editor) => {
      updateCostStatusBar(editor);
    })
  );

  context.subscriptions.push(
    vscode.window.onDidChangeTextEditorSelection((event) => {
      if (event && event.textEditor === vscode.window.activeTextEditor) {
        updateCostStatusBar(event.textEditor);
      }
    })
  );

  const fixAllKind = vscode.CodeActionKind.SourceFixAll.append('bqpls');

  context.subscriptions.push(
    vscode.languages.registerCodeActionsProvider(
      selector,
      {
        async provideCodeActions(document, range, codeActionContext, token) {
          await client.ensureDocumentOpen(document);
          const ours = (codeActionContext.diagnostics || []).filter((d) => rawDiagnostics.has(d));
          const params = {
            textDocument: { uri: document.uri.toString() },
            range: toLspRange(range),
            context: {
              diagnostics: ours.map((d) => rawDiagnostics.get(d)),
              triggerKind: codeActionContext.triggerKind === vscode.CodeActionTriggerKind.Automatic ? 2 : 1
            }
          };
          if (codeActionContext.only) {
            params.context.only = [codeActionContext.only.value];
          }
          const res = await client.sendRequest('textDocument/codeAction', params, token);
          if (!Array.isArray(res)) {
            return [];
          }
          return res.filter((item) => item && item.title).map((item) => convertLspCodeAction(item, ours));
        },
        async resolveCodeAction(action, token) {
          const raw = rawCodeActions.get(action);
          if (!raw) {
            return action;
          }
          const res = await client.sendRequest('codeAction/resolve', raw, token);
          if (res && res.edit) {
            action.edit = toWorkspaceEdit(res.edit);
          }
          return action;
        }
      },
      {
        providedCodeActionKinds: [vscode.CodeActionKind.QuickFix, fixAllKind]
      }
    )
  );

  const requestFixAllEdit = async (document, token) => {
    await client.ensureDocumentOpen(document);
    const res = await client.sendRequest(
      'textDocument/codeAction',
      {
        textDocument: { uri: document.uri.toString() },
        range: toLspRange(document.validateRange(new vscode.Range(0, 0, document.lineCount, 0))),
        context: { diagnostics: [], only: [fixAllKind.value] }
      },
      token
    );
    if (!Array.isArray(res)) {
      return null;
    }
    let item = res.find((a) => a && a.kind === fixAllKind.value);
    if (item && !item.edit) {
      item = await client.sendRequest('codeAction/resolve', item, token);
    }
    return item && item.edit ? item.edit : null;
  };

  context.subscriptions.push(
    vscode.commands.registerCommand('bqpls.fixAll', async (targetUri) => {
      let uriStr = typeof targetUri === 'string' && targetUri ? targetUri : '';
      const editor = vscode.window.activeTextEditor;
      if (!uriStr && editor && editor.document.languageId === LANGUAGE_ID) {
        await client.ensureDocumentOpen(editor.document);
        uriStr = editor.document.uri.toString();
      }
      if (!uriStr) {
        return;
      }
      try {
        await client.sendRequest('workspace/executeCommand', {
          command: 'bqpls.applyFixAll',
          arguments: [uriStr]
        });
      } catch (err) {
        output.appendLine(`Failed to fix all bqlint problems: ${err.message}`);
      }
    })
  );

  context.subscriptions.push(
    vscode.workspace.onWillSaveTextDocument((event) => {
      if (event.document.languageId !== LANGUAGE_ID) {
        return;
      }
      if (!vscode.workspace.getConfiguration('bqpls', event.document.uri).get('lint.fixOnSave')) {
        return;
      }
      const uriStr = event.document.uri.toString();
      event.waitUntil(
        requestFixAllEdit(event.document)
          .then((edit) => textEditsFor(edit, uriStr))
          .catch((err) => {
            output.appendLine(`bqlint fix-on-save failed: ${err.message}`);
            return [];
          })
      );
    })
  );

  context.subscriptions.push(
    vscode.languages.registerDocumentFormattingEditProvider(selector, {
      async provideDocumentFormattingEdits(document, options, token) {
        await client.ensureDocumentOpen(document);
        const res = await client.sendRequest(
          'textDocument/formatting',
          {
            textDocument: { uri: document.uri.toString() },
            options: {
              tabSize: options.tabSize,
              insertSpaces: options.insertSpaces
            }
          },
          token
        );
        if (!Array.isArray(res)) {
          return [];
        }
        return res.map((ed) => vscode.TextEdit.replace(fromLspRange(ed.range), ed.newText || ''));
      }
    })
  );

  context.subscriptions.push(
    vscode.workspace.onDidOpenTextDocument((doc) => {
      if (doc.languageId === LANGUAGE_ID) {
        client.ensureStarted().then(() => client.didOpen(doc)).catch((err) => {
          output.appendLine(`Failed to open document in bqpls: ${err.message}`);
        });
      }
    })
  );

  context.subscriptions.push(
    vscode.workspace.onDidChangeTextDocument((event) => {
      if (event.document.languageId === LANGUAGE_ID) {
        const eventVersion = event.document.version;
        client.ensureStarted().then(() => client.didChange(event, eventVersion)).catch((err) => {
          output.appendLine(`Failed to sync change to bqpls: ${err.message}`);
        });
      }
    })
  );

  context.subscriptions.push(
    vscode.workspace.onDidSaveTextDocument((doc) => {
      if (doc.languageId === LANGUAGE_ID || isConfigFileName(doc.fileName)) {
        client.ensureStarted().then(() => client.didSave(doc)).catch((err) => {
          output.appendLine(`Failed to notify save to bqpls: ${err.message}`);
        });
      }
    })
  );

  context.subscriptions.push(
    vscode.workspace.onDidCloseTextDocument((doc) => {
      if (doc.languageId === LANGUAGE_ID) {
        costByUri.delete(doc.uri.toString());
        updateCostStatusBar();
        client.didClose(doc);
      }
    })
  );

  if (typeof vscode.workspace.createFileSystemWatcher === 'function') {
    const configWatcher = vscode.workspace.createFileSystemWatcher('**/.bqlang/config.toml');
    const notifyConfigChange = (uri, changeType) => {
      if (!uri) {
        return;
      }
      client.ensureStarted().then(() => {
        client.sendNotification('workspace/didChangeWatchedFiles', {
          changes: [{ uri: uri.toString(), type: changeType }]
        });
      }).catch((err) => {
        output.appendLine(`Failed to notify config change to bqpls: ${err.message}`);
      });
    };
    configWatcher.onDidCreate((uri) => notifyConfigChange(uri, 1));
    configWatcher.onDidChange((uri) => notifyConfigChange(uri, 2));
    configWatcher.onDidDelete((uri) => notifyConfigChange(uri, 3));
    context.subscriptions.push(configWatcher);
  }

  context.subscriptions.push(
    vscode.workspace.onDidChangeConfiguration((event) => {
      if (event.affectsConfiguration('bqpls.path')) {
        client.restart().catch((err) => {
          output.appendLine(`Failed to restart bqpls: ${err.message}`);
        });
        return;
      }
      if (
        LSP_SETTING_KEYS.some((key) => event.affectsConfiguration(`bqpls.${key}`)) ||
        LINT_SERVER_SETTING_KEYS.some((key) => event.affectsConfiguration(`bqpls.lint.${key}`))
      ) {
        if (event.affectsConfiguration('bqpls.costCurrencySymbol')) {
          updateCostStatusBar();
        }
        client.ensureStarted().then(() => {
          client.sendNotification('workspace/didChangeConfiguration', {
            settings: readLspSettings()
          });
        }).catch((err) => {
          output.appendLine(`Failed to sync bqpls configuration: ${err.message}`);
        });
      }
    })
  );

  client.ensureStarted().catch((err) => {
    output.appendLine(`Initial bqpls startup failed: ${err.message}`);
  });
}

async function deactivate() {
  if (activeClient) {
    const client = activeClient;
    activeClient = null;
    await client.dispose();
  }
}

module.exports = {
  activate,
  deactivate
};
