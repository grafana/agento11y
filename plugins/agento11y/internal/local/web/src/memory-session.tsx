import type { CSSProperties, ReactNode } from 'react';
import { createContext, useContext, useEffect, useId, useRef, useState } from 'react';
import type { ToolCallRow, TranscriptWorkBlock } from './detail';
import { formatAgo } from './formatters';
import {
  exceedsMemoryLimit,
  type MemoryMatches,
  type MemoryNote,
  type MemoryScope,
  type MemorySource,
  memoryPreview,
  memoryScope,
  saveMemory,
  searchMemories,
} from './memory-api';
import { MemoryEditor, ScopePreview } from './memory-editor';
import { conversationPath, fieldInput, isPlainLeftClick } from './routing';
import { Icon } from './shell';
import type { Generation } from './types';

export interface SessionMemoryProps {
  notes?: MemoryNote[];
  error: string | null;
  refresh: () => void;
  open: (search?: string, focusID?: string) => void;
  source: (source: MemorySource) => void;
}

interface RowMemory {
  directory: string;
  previous?: ToolCallRow;
  retrieved: MemoryNote[];
  /** Retrieved notes whose text changed after the retrieval. */
  earlier: Set<MemoryNote>;
  saved: MemoryNote[];
}

interface Session extends SessionMemoryProps {
  id: string;
  rows: Map<ToolCallRow, RowMemory>;
}

export const SessionMemory = createContext<Session | null>(null);

export function memoryToolName(name: string) {
  return /^(?:mcp__agento11y__|agento11y_)(memory_(?:search|save|find|propose))$/.exec(name)?.[1];
}

function* groupCalls(group: Pick<TranscriptWorkBlock, 'calls' | 'subruns'>): Generator<ToolCallRow> {
  yield* group.calls;
  for (const run of group.subruns) yield* groupCalls(run);
}

export function sessionMemory(
  props: SessionMemoryProps,
  id: string,
  steps: Generation[],
  groups: TranscriptWorkBlock[],
  blocked: (id: string) => boolean,
): Session {
  const generations = new Map(steps.map((step) => [step.generation_id, step]));
  const rows = new Map<ToolCallRow, RowMemory>();
  const calls = new Map<string, ToolCallRow>();
  const counts = new Map<string, number>();
  const failures = new Map<string, ToolCallRow>();
  const callKey = (gen: Generation, id: string) => `${!!gen.imported}:${id}`;
  for (const step of steps) {
    for (const message of step.output || []) {
      for (const part of message.parts || []) {
        if (!part.tool_call?.id) continue;
        const key = callKey(step, part.tool_call.id);
        counts.set(key, (counts.get(key) || 0) + 1);
      }
    }
  }
  function collect(call: ToolCallRow) {
    const gen = generations.get(call.genId);
    if (!gen || !call.id) return;
    // A name-only transcript match cannot identify a source or a retrieval.
    const key = callKey(gen, call.id);
    if (counts.get(key) !== 1 || call.result?.tool_call_id !== call.id) return;
    calls.set(key, call);
    const directory = gen.cwd || '';
    const previous = failures.get(call.runId);
    rows.set(call, {
      directory,
      previous: gen.agent_name ? previous : undefined,
      retrieved: [],
      earlier: new Set(),
      saved: [],
    });
    if (call.failed) failures.set(call.runId, call);
  }
  for (const group of groups) {
    for (const call of groupCalls(group)) collect(call);
  }
  function record(note: MemoryNote, ref: MemorySource, kind: 'saved' | 'retrieved') {
    if (ref.conversation_id !== id || !ref.generation_id) return;
    const gen = generations.get(ref.generation_id);
    if (!gen) return;
    const call = calls.get(callKey(gen, ref.tool_call_id));
    if (!call || call.genId !== ref.generation_id) return;
    const row = rows.get(call);
    if (!row || row[kind].includes(note)) return;
    if (kind === 'retrieved') {
      if (gen.imported || gen.agent_name !== ref.agent || call.failed || blocked(call.id)) return;
      const tool = memoryToolName(call.name);
      if (tool !== 'memory_search' && tool !== 'memory_find') return;
      if (!call.result?.content?.trim() && !call.result?.content_json) return;
    }
    row[kind].push(note);
    if (kind === 'retrieved' && ref.earlier_version) row.earlier.add(note);
  }
  for (const note of props.notes || []) {
    if (note.status !== 'saved') continue;
    record(note, note.source, 'saved');
    for (const ref of note.retrievals || []) record(note, ref, 'retrieved');
  }
  return { ...props, id, rows };
}

export function GroupRetrievals({ block }: { block: TranscriptWorkBlock }) {
  const session = useContext(SessionMemory);
  if (!session) return null;
  let count = 0;
  for (const call of groupCalls(block)) count += session.rows.get(call)?.retrieved.length || 0;
  return count ? (
    <span style={{ fontFamily: 'var(--fontFamilyMonospace)', fontSize: 11, color: 'var(--brand-orange-text)' }}>
      · {count} {count === 1 ? 'memory' : 'memories'} retrieved
    </span>
  ) : null;
}

const panel: CSSProperties = {
  marginTop: 10,
  padding: '12px 14px',
  maxWidth: 680,
  background: 'var(--bg-secondary)',
  border: '1px solid var(--border-weak)',
  borderRadius: 2,
  fontSize: 12,
  color: 'var(--fg2)',
  lineHeight: 1.6,
  overflowWrap: 'anywhere',
};
const action: CSSProperties = {
  display: 'inline-flex',
  gap: 5,
  alignItems: 'center',
  padding: '3px 6px',
  border: 0,
  borderRadius: 2,
  cursor: 'pointer',
  color: 'var(--fg2)',
  fontFamily: 'var(--fontFamily)',
  fontSize: 12,
};

function MemoryLink({
  session,
  children,
  note,
  search,
  call,
}: {
  session: Session;
  children: ReactNode;
  note?: MemoryNote;
  search?: string;
  call?: ToolCallRow;
}) {
  return (
    <a
      href="/memory"
      style={{ color: 'var(--fg-link)' }}
      onClick={(event) => {
        if (!isPlainLeftClick(event)) return;
        event.preventDefault();
        if (call) rememberCall(call);
        session.open(search, note?.id);
      }}
    >
      {children}
    </a>
  );
}

function rememberCall(call: ToolCallRow) {
  window.history.replaceState({ ...window.history.state, memoryCall: call.id, memoryGeneration: call.genId }, '');
}

export function SessionMemories({ session }: { session: Session }) {
  const entries = Array.from(session.rows.values());
  const retrieved = entries.flatMap((row) => row.retrieved);
  const saved = entries.flatMap((row) => row.saved);
  const notes = new Set([...retrieved, ...saved]);
  return (
    <div style={{ fontSize: 12, lineHeight: 1.5, color: 'var(--fg2)', overflowWrap: 'anywhere' }}>
      {session.error ? (
        <>
          {session.error}{' '}
          <button type="button" className="export-dialog-button" onClick={session.refresh}>
            Retry
          </button>
        </>
      ) : !session.notes ? (
        'Loading memories…'
      ) : !notes.size ? (
        'Nothing saved from this session yet. Open a tool result and choose Save memory to write a note.'
      ) : (
        <>
          {retrieved.length > 0 && <div>{retrieved.length} retrieved</div>}
          {Array.from(notes, (note) => (
            <div
              key={note.id}
              style={{ ...panel, background: 'var(--memory-row-bg)', borderLeft: '2px solid var(--brand-orange)' }}
            >
              <MemoryLink session={session} note={note}>
                {memoryPreview(note.content)}
              </MemoryLink>
              <div>
                Saved from {note.source.agent}, {formatAgo(note.approved_at || note.created_at, Date.now())}
              </div>
            </div>
          ))}
        </>
      )}
      <div style={{ marginTop: 6 }}>
        <MemoryLink session={session}>Open Memory</MemoryLink>
      </div>
    </div>
  );
}

function NoteLinks({ note, session, call }: { note: MemoryNote; session: Session; call: ToolCallRow }) {
  const source = note.source;
  return (
    <div
      style={{ display: 'flex', flexWrap: 'wrap', gap: '3px 14px', fontSize: 12, lineHeight: 1.6, color: 'var(--fg2)' }}
    >
      <span>
        Saved from a {source.agent} session{note.auto_approved && ', approved automatically'}.
      </span>
      <MemoryLink session={session} note={note} call={call}>
        View in Memory
      </MemoryLink>
      {source.generation_id ? (
        <a
          href={conversationPath(source.conversation_id, source.generation_id)}
          style={{ color: 'var(--fg-link)' }}
          onClick={(event) => {
            if (!isPlainLeftClick(event)) return;
            event.preventDefault();
            rememberCall(call);
            session.source(source);
          }}
        >
          View original session
        </a>
      ) : (
        <span>Original session unavailable</span>
      )}
    </div>
  );
}

function Lookup({
  session,
  call,
  directory,
  close,
}: {
  session: Session;
  call: ToolCallRow;
  directory: string;
  close: () => void;
}) {
  const { notes } = session;
  const errorID = useId();
  const [result, setResult] = useState<MemoryMatches>();
  const [error, setError] = useState('');
  const [search, setSearch] = useState(() => {
    // A failed call can supply a starting query. Never search arbitrary successful output.
    const text = call.failed ? diagnosticText(call.result) : '';
    return { query: exceedsMemoryLimit(text) ? errorLine(text) : text, notesAtStart: notes };
  });
  const { query } = search;
  const [draft, setDraft] = useState(() => query.replace(/\r?\n/g, ' '));
  const input = useRef<HTMLInputElement>(null);
  useEffect(() => {
    input.current?.focus();
  }, []);
  const same = (note: MemoryNote) => (n: MemoryNote) =>
    n.status === 'saved' && n.id === note.id && n.revision === note.revision;
  const stale =
    notes &&
    notes !== search.notesAtStart &&
    result &&
    (result.matches.some((match) => !notes.some(same(match))) ||
      notes.some((note) => note.status === 'saved' && !search.notesAtStart?.some(same(note))));
  useEffect(() => {
    if (!stale) return;
    setResult(undefined);
    setSearch({ query, notesAtStart: notes });
  }, [stale, query, notes]);
  useEffect(() => {
    const { query } = search;
    if (!query) return;
    const controller = new AbortController();
    setError('');
    setResult(undefined);
    searchMemories(directory, query, controller.signal)
      .then((response) => {
        if (!controller.signal.aborted) setResult(response);
      })
      .catch((e) => {
        if (!controller.signal.aborted) setError(e instanceof Error ? e.message : 'Could not search Memory.');
      });
    return () => controller.abort();
  }, [directory, search]);
  const terms = result?.terms?.join(' ') || query;
  return (
    <div style={panel}>
      <form
        style={{ display: 'flex', flexWrap: 'wrap', gap: 8, alignItems: 'end', marginBottom: 8 }}
        onKeyDown={(event) => {
          if (event.key === 'Escape') {
            event.stopPropagation();
            close();
          }
        }}
        onSubmit={(event) => {
          event.preventDefault();
          const query = draft.trim();
          setResult(undefined);
          if (!query || exceedsMemoryLimit(draft)) {
            setSearch({ query: '', notesAtStart: notes });
            setError(!query ? 'Enter a search term.' : 'Shorten the query to 8,192 bytes or fewer.');
            input.current?.focus();
            return;
          }
          setSearch({ query, notesAtStart: notes });
        }}
      >
        <label style={{ flex: '1 1 240px', minWidth: 0 }}>
          Search saved memories
          <input
            ref={input}
            type="search"
            required
            aria-describedby={error ? errorID : undefined}
            autoComplete="off"
            style={{ ...fieldInput, outline: undefined }}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
          />
        </label>
        <button type="submit" className="export-dialog-button">
          Search
        </button>
      </form>
      {error ? (
        <div role="alert" id={errorID} style={{ color: 'var(--error-text)' }}>
          {error}
        </div>
      ) : !query ? (
        <div>
          Search notes for <code>{directory}</code> and its parent directories.
        </div>
      ) : !result || stale ? (
        <div role="status">Searching saved memories…</div>
      ) : (
        <>
          <div role="status">
            {!result.matches.length && <strong style={{ color: 'var(--fg1)' }}>No matching memory. </strong>}
            Searched {result.searched} {result.searched === 1 ? 'note' : 'notes'} for <code>{terms}</code> in{' '}
            <code>{result.directory}</code> and its parent directories.
          </div>
          {result.matches.map((note) => (
            <div key={note.id} style={{ margin: '8px 0' }}>
              <div style={{ whiteSpace: 'pre-wrap', color: 'var(--fg1)' }}>{note.content}</div>
              <ScopePreview scope={note} />
              <NoteLinks note={note} session={session} call={call} />
            </div>
          ))}
          <MemoryLink session={session} search={terms} call={call}>
            Search all directories
          </MemoryLink>
        </>
      )}
    </div>
  );
}

function toolOutput(value: unknown): string {
  if (typeof value === 'string') return value;
  if (!value || typeof value !== 'object') return '';
  if ('output' in value && typeof value.output === 'string') return value.output;
  const parts = 'content' in value ? value.content : value;
  if (typeof parts === 'string') return parts;
  if (Array.isArray(parts)) {
    return parts
      .filter((part) => part?.type === 'text' && typeof part.text === 'string')
      .map((part) => part.text)
      .join('\n');
  }
  return ['stdout' in value && value.stdout, 'stderr' in value && value.stderr]
    .filter((stream) => typeof stream === 'string')
    .join('\n');
}

// biome-ignore lint/suspicious/noControlCharactersInRegex: ANSI color sequences start with the escape character.
const ansiSequence = /\x1b\[[0-?]*[ -/]*[@-~]/g;

function diagnosticText(result: ToolCallRow['result'] | undefined) {
  return toolOutput(result?.content || result?.content_json)
    .replace(ansiSequence, '')
    .split('\n')
    .filter((line) => !/^\s*(?:===\s+(?:RUN|PAUSE|CONT|NAME)\b|---\s+(?:PASS|SKIP):)/.test(line))
    .join('\n')
    .trim();
}

function errorLine(text: string) {
  const lines = text
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
  const failures = lines.filter((line) => /\bfail:|\b(?:error|failed|failure|exception|panic|fatal)\b/i.test(line));
  const candidates = failures.length
    ? failures
    : lines.filter((line) => /\b(?:[A-Z]+\d{2,}|[Tt]est[A-Z0-9_]\w*)\b/.test(line));
  const diagnostic = lines.length === 1 ? lines[0] : new Set(candidates).size === 1 ? candidates[0] : '';
  return diagnostic && diagnostic.length <= 512 ? diagnostic : '';
}

function command(call: ToolCallRow) {
  if (call.failed || !call.input || typeof call.input !== 'object') return '';
  const value = call.input.command ?? call.input.cmd;
  return typeof value === 'string' ? value.trim() : '';
}

export function MemoryResult({
  session,
  row,
  call,
  header,
  children,
}: {
  session: Session;
  row: RowMemory;
  call: ToolCallRow;
  header: ReactNode;
  children: ReactNode;
}) {
  const [mode, setMode] = useState<'search' | 'save' | null>(null);
  const [saved, setSaved] = useState(false);
  const [scope, setScope] = useState<MemoryScope>();
  const [scopeError, setScopeError] = useState('');
  const checkScope = mode === 'save' && !!row.directory;
  useEffect(() => {
    if (!checkScope) return;
    const controller = new AbortController();
    const source = { conversation_id: session.id, generation_id: call.genId, tool_call_id: call.id };
    memoryScope(source, controller.signal)
      .then((scope) => {
        if (!controller.signal.aborted) setScope(scope);
      })
      .catch((e) => {
        if (!controller.signal.aborted)
          setScopeError(e instanceof Error ? e.message : 'Could not check the directory.');
      });
    return () => controller.abort();
  }, [checkScope, session.id, call.genId, call.id]);
  const saveButton = useRef<HTMLButtonElement>(null);
  const searchButton = useRef<HTMLButtonElement>(null);
  const pending = useRef<AbortController | null>(null);
  useEffect(() => () => pending.current?.abort(), []);
  function close() {
    (mode === 'save' ? saveButton : searchButton).current?.focus();
    setMode(null);
    setScope(undefined);
    setScopeError('');
  }
  return (
    <div style={{ overflowWrap: 'anywhere' }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, alignItems: 'center', marginBottom: 6 }}>
        {header}
        <div style={{ marginLeft: 'auto', display: 'flex', flexWrap: 'wrap', gap: 6 }}>
          {(['search', 'save'] as const).map((kind) => (
            <button
              type="button"
              key={kind}
              ref={kind === 'search' ? searchButton : saveButton}
              aria-expanded={mode === kind}
              aria-disabled={mode === 'save' && !!row.directory}
              style={{ ...action, background: mode === kind ? 'var(--action-hover)' : 'transparent' }}
              onClick={() => {
                if (mode === 'save' && row.directory) return;
                setSaved(false);
                setMode(mode === kind ? null : kind);
              }}
            >
              <Icon name={kind === 'search' ? 'search' : 'bookmark'} size={13} />
              {kind === 'search' ? 'Search memory' : 'Save memory'}
            </button>
          ))}
        </div>
      </div>
      {children}
      {row.retrieved.map((note) => (
        <div key={note.id} style={{ marginTop: 8, fontSize: 12, color: 'var(--fg1)' }}>
          {memoryPreview(note.content)}
          {row.earlier.has(note) && (
            <div style={{ color: 'var(--fg2)' }}>This note changed after the agent retrieved it.</div>
          )}
          <ScopePreview scope={note} />
          <NoteLinks note={note} session={session} call={call} />
        </div>
      ))}
      {saved && (
        <div role="status" style={{ color: 'var(--success-text)', fontSize: 12 }}>
          Memory saved.
        </div>
      )}
      {mode &&
        (!row.directory ? (
          <div role="alert">The working directory was not recorded for this call.</div>
        ) : mode === 'search' ? (
          <Lookup session={session} call={call} directory={row.directory} close={close} />
        ) : !scope ? (
          <div style={panel}>
            {scopeError ? <span role="alert">{scopeError}</span> : 'Checking the directory…'}{' '}
            <button type="button" className="export-dialog-button" onClick={close}>
              Cancel
            </button>
          </div>
        ) : (
          <div className="memory-save" style={{ marginTop: 12 }}>
            <MemoryEditor
              manual
              scope={scope}
              initial={[errorLine(diagnosticText(row.previous?.result)), command(call)].filter(Boolean).join('\n\n')}
              onCancel={close}
              onSave={async (content) => {
                const controller = new AbortController();
                pending.current = controller;
                await saveMemory(
                  {
                    conversation_id: session.id,
                    generation_id: call.genId,
                    tool_call_id: call.id,
                    directory: scope.directory,
                    scope_key: scope.scope_key,
                  },
                  content,
                  controller.signal,
                );
                if (controller.signal.aborted) return;
                setSaved(true);
                close();
                session.refresh();
              }}
            />
          </div>
        ))}
    </div>
  );
}
