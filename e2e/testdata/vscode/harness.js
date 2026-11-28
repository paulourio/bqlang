'use strict';

// Headless harness for the bundled VS Code extension: it stubs the `vscode`
// module, activates extension.js against a real `bqpls serve` process, and
// drives the quick-fix, fix-all, applyEdit, and fix-on-save glue.
//
// Usage: node harness.js <extension.js> <workspace-dir> <query.sql>

const Module = require('module');
const fs = require('fs');
const path = require('path');

const [extPath, wsDir, sqlPath] = process.argv.slice(2);
const sqlText = fs.readFileSync(sqlPath, 'utf8');

function fail(msg) {
  process.stderr.write(`HARNESS FAIL: ${msg}\n`);
  process.exit(1);
}

function assert(cond, msg) {
  if (!cond) {
    fail(msg);
  }
}

class Position {
  constructor(line, character) {
    this.line = line;
    this.character = character;
  }
}

class Range {
  constructor(a, b, c, d) {
    if (a instanceof Position) {
      this.start = a;
      this.end = b;
    } else {
      this.start = new Position(a, b);
      this.end = new Position(c, d);
    }
  }
}

function makeUri(str) {
  const fsPath = str.startsWith('file://') ? decodeURIComponent(str.slice('file://'.length)) : str;
  return { scheme: 'file', fsPath, toString: () => str };
}

class CodeActionKind {
  constructor(value) {
    this.value = value;
  }
  append(part) {
    return new CodeActionKind(this.value ? `${this.value}.${part}` : part);
  }
}
CodeActionKind.Empty = new CodeActionKind('');
CodeActionKind.QuickFix = new CodeActionKind('quickfix');
CodeActionKind.Source = new CodeActionKind('source');
CodeActionKind.SourceFixAll = new CodeActionKind('source.fixAll');

class WorkspaceEdit {
  constructor() {
    this.replacements = [];
  }
  replace(uri, range, newText) {
    this.replacements.push({ uri: uri.toString(), range, newText });
  }
}

class Disposable {
  dispose() {}
}

const registered = { codeActions: null, commands: new Map(), willSave: [] };
const appliedEdits = [];
const logs = [];
const config = { 'lint.fixOnSave': true };
const collections = [];

const docUri = makeUri(`file://${sqlPath}`);
const doc = {
  uri: docUri,
  fileName: sqlPath,
  languageId: 'bqlang',
  version: 1,
  getText: () => sqlText,
  lineCount: sqlText.split('\n').length,
  validateRange: (r) => r
};

const vscodeStub = {
  Position,
  Range,
  CodeActionKind,
  WorkspaceEdit,
  CodeActionTriggerKind: { Invoke: 1, Automatic: 2 },
  DiagnosticSeverity: { Error: 0, Warning: 1, Information: 2, Hint: 3 },
  DiagnosticTag: { Unnecessary: 1, Deprecated: 2 },
  StatusBarAlignment: { Left: 1, Right: 2 },
  Uri: { parse: makeUri, file: (p) => makeUri(`file://${p}`) },
  Diagnostic: class {
    constructor(range, message, severity) {
      this.range = range;
      this.message = message;
      this.severity = severity;
    }
  },
  CodeAction: class {
    constructor(title, kind) {
      this.title = title;
      this.kind = kind;
    }
  },
  TextEdit: { replace: (range, newText) => ({ range, newText }) },
  EventEmitter: class {
    constructor() {
      this.event = () => new Disposable();
    }
    fire() {}
    dispose() {}
  },
  SemanticTokensLegend: class {
    constructor(types, mods) {
      this.tokenTypes = types;
      this.tokenModifiers = mods;
    }
  },
  CancellationError: class extends Error {},
  ThemeColor: class {},
  MarkdownString: class {},
  window: {
    activeTextEditor: { document: doc, selection: { active: new Position(0, 0) } },
    createOutputChannel: () => ({ appendLine: (s) => logs.push(s), dispose() {} }),
    createStatusBarItem: () => ({ show() {}, hide() {}, dispose() {} }),
    onDidChangeActiveTextEditor: () => new Disposable(),
    onDidChangeTextEditorSelection: () => new Disposable()
  },
  workspace: {
    workspaceFolders: [{ uri: makeUri(`file://${wsDir}`), name: 'ws' }],
    textDocuments: [doc],
    getConfiguration: () => ({ get: (k) => config[k], inspect: () => undefined }),
    applyEdit: (we) => {
      appliedEdits.push(we);
      return Promise.resolve(true);
    },
    onDidOpenTextDocument: () => new Disposable(),
    onDidChangeTextDocument: () => new Disposable(),
    onDidSaveTextDocument: () => new Disposable(),
    onDidCloseTextDocument: () => new Disposable(),
    onDidChangeConfiguration: () => new Disposable(),
    onWillSaveTextDocument: (fn) => {
      registered.willSave.push(fn);
      return new Disposable();
    }
  },
  commands: {
    registerCommand: (name, fn) => {
      registered.commands.set(name, fn);
      return new Disposable();
    }
  },
  languages: {
    createDiagnosticCollection: () => {
      const m = new Map();
      const coll = {
        set: (uri, diags) => m.set(uri.toString(), diags),
        get: (uri) => m.get(uri.toString()),
        delete: (uri) => m.delete(uri.toString()),
        dispose() {}
      };
      collections.push(coll);
      return coll;
    },
    registerCodeActionsProvider: (_sel, provider, meta) => {
      registered.codeActions = { provider, meta };
      return new Disposable();
    }
  }
};

// Any other languages.register*Provider is accepted and ignored.
vscodeStub.languages = new Proxy(vscodeStub.languages, {
  get: (target, prop) => (prop in target ? target[prop] : () => new Disposable())
});

const origLoad = Module._load;
Module._load = function load(request, parent, isMain) {
  if (request === 'vscode') {
    return vscodeStub;
  }
  return origLoad.call(this, request, parent, isMain);
};

// Applies UTF-16 LSP-style ranges (JS strings are UTF-16) to text.
function applyReplacements(text, reps) {
  const lines = text.split('\n');
  const offsetOf = (pos) => {
    let off = 0;
    for (let i = 0; i < pos.line; i++) {
      off += lines[i].length + 1;
    }
    return off + pos.character;
  };
  const spans = reps
    .map((r) => ({ s: offsetOf(r.range.start), e: offsetOf(r.range.end), t: r.newText }))
    .sort((a, b) => b.s - a.s);
  let out = text;
  for (const sp of spans) {
    out = out.slice(0, sp.s) + sp.t + out.slice(sp.e);
  }
  return out;
}

const token = { isCancellationRequested: false, onCancellationRequested: () => new Disposable() };

async function waitFor(pred, what) {
  const deadline = Date.now() + 60000;
  while (Date.now() < deadline) {
    const v = pred();
    if (v) {
      return v;
    }
    await new Promise((r) => setTimeout(r, 50));
  }
  fail(`timed out waiting for ${what}; logs:\n${logs.join('\n')}`);
  return null;
}

async function main() {
  const ext = require(path.resolve(extPath));
  ext.activate({ subscriptions: [] });

  const diags = await waitFor(() => {
    const list = collections.length > 0 ? collections[0].get(docUri) : null;
    return list && list.some((d) => d.code && d.code.value === 'AL09') ? list : null;
  }, 'AL09 diagnostic');

  const al09 = diags.find((d) => d.code && d.code.value === 'AL09');
  assert(Array.isArray(al09.tags) && al09.tags.includes(1), 'AL09 lacks DiagnosticTag.Unnecessary');
  assert(al09.code.target && al09.code.target.toString().includes('al09'), 'AL09 lacks codeDescription link');

  const cv04 = diags.find((d) => d.code && d.code.value === 'CV04');
  assert(cv04, 'CV04 diagnostic missing');

  assert(registered.codeActions, 'code action provider not registered');
  const kinds = registered.codeActions.meta.providedCodeActionKinds.map((k) => k.value);
  assert(kinds.includes('quickfix') && kinds.includes('source.fixAll.bqpls'), `kinds ${kinds}`);

  const provider = registered.codeActions.provider;
  const quick = await provider.provideCodeActions(doc, cv04.range, { diagnostics: [cv04], triggerKind: 1 }, token);
  const fix = quick.find((a) => a.title.startsWith('CV04:'));
  assert(fix && fix.isPreferred && fix.kind.value === 'quickfix', 'CV04 preferred quick fix missing');
  assert(fix.diagnostics && fix.diagnostics[0] === cv04, 'quick fix does not reference its diagnostic');
  const quickText = applyReplacements(sqlText, fix.edit.replacements);
  assert(quickText.includes('COUNT(*)'), `quick fix produced ${quickText}`);
  assert(quick.some((a) => a.title === 'Disable CV04 for this line'), 'noqa action missing');

  const source = await provider.provideCodeActions(
    doc,
    cv04.range,
    { diagnostics: [], only: CodeActionKind.SourceFixAll, triggerKind: 1 },
    token
  );
  assert(source.length === 1 && source[0].kind.value === 'source.fixAll.bqpls', 'fix-all action missing');
  assert(!source[0].edit, 'fix-all edit should be deferred');
  const resolved = await provider.resolveCodeAction(source[0], token);
  const fixedText = applyReplacements(sqlText, resolved.edit.replacements);
  assert(fixedText.includes('COUNT(*)') && !fixedText.includes('a AS a'), `fix-all produced ${fixedText}`);

  await registered.commands.get('bqpls.fixAll')();
  assert(appliedEdits.length === 1, 'bqpls.fixAll did not round-trip workspace/applyEdit');
  assert(applyReplacements(sqlText, appliedEdits[0].replacements) === fixedText, 'applyEdit differs from fix-all');

  const pending = [];
  for (const fn of registered.willSave) {
    fn({ document: doc, waitUntil: (p) => pending.push(p) });
  }
  assert(pending.length === 1, 'fix-on-save did not participate');
  const saveEdits = await pending[0];
  const savedText = applyReplacements(sqlText, saveEdits.map((e) => ({ range: e.range, newText: e.newText })));
  assert(savedText === fixedText, `fix-on-save produced ${savedText}`);

  await ext.deactivate();
  process.stdout.write('HARNESS OK\n');
  process.exit(0);
}

main().catch((err) => fail(err && err.stack ? err.stack : String(err)));
