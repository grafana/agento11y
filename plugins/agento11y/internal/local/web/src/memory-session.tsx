import type { CSSProperties, ReactNode } from 'react';
import { createContext, useContext, useEffect, useRef, useState } from 'react';
import type { ToolCallRow, TranscriptWorkBlock } from './detail';
import { formatAgo } from './formatters';
import {
  findMemories,
  type MemoryMatches,
  type MemoryNote,
  type MemorySource,
  memoryScope,
  saveMemory,
} from './memory-api';
import { MemoryEditor } from './memory-editor';
import { conversationPath, isPlainLeftClick } from './routing';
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
    for (const call of group.calls) collect(call);
    for (const run of group.subruns) for (const call of run.calls) collect(call);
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
      if (call.name !== 'mcp__agento11y__memory_find') return;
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
  const calls = block.calls.concat(block.subruns.flatMap((run) => run.calls));
  const count = calls.reduce((sum, call) => sum + (session.rows.get(call)?.retrieved.length || 0), 0);
  return count ? (
    <span style={{ fontFamily: 'var(--fontFamilyMonospace)', fontSize: 11, color: 'var(--brand-orange-text)' }}>
      · {count} {count === 1 ? 'fix' : 'fixes'} from memory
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
        'Nothing saved from this session yet. Open a tool result and choose Save fix to keep the solution for next time.'
      ) : (
        <>
          {retrieved.length > 0 && <div>{retrieved.length} retrieved</div>}
          {Array.from(notes, (note) => (
            <div
              key={note.id}
              style={{ ...panel, background: 'var(--memory-row-bg)', borderLeft: '2px solid var(--brand-orange)' }}
            >
              <MemoryLink session={session} note={note}>
                {note.problem}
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

function FixLinks({ note, session, call }: { note: MemoryNote; session: Session; call: ToolCallRow }) {
  const source = note.source;
  return (
    <div
      style={{ display: 'flex', flexWrap: 'wrap', gap: '3px 14px', fontSize: 12, lineHeight: 1.6, color: 'var(--fg2)' }}
    >
      <span>Saved from a {source.agent} session.</span>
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

function Lookup({ session, call, directory }: { session: Session; call: ToolCallRow; directory: string }) {
  const { notes } = session;
  const [result, setResult] = useState<MemoryMatches>();
  const [error, setError] = useState('');
  const [search, setSearch] = useState(() => {
    const text = diagnosticText(call.result);
    return { query: new TextEncoder().encode(text).length > 8192 ? errorLine(text) : text, notesAtStart: notes };
  });
  const { query } = search;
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
    findMemories(directory, query, controller.signal)
      .then((response) => {
        if (!controller.signal.aborted) setResult(response);
      })
      .catch((e) => {
        if (!controller.signal.aborted) setError(e instanceof Error ? e.message : 'Could not search Memory.');
      });
    return () => controller.abort();
  }, [directory, search]);
  if (!query || error)
    return (
      <form
        style={panel}
        onSubmit={(event) => {
          event.preventDefault();
          const query = String(new FormData(event.currentTarget).get('error')).trim();
          setSearch({ query, notesAtStart: notes });
        }}
      >
        {error && <div role="alert">{error}</div>}
        <label>
          Error to look for <input name="error" required defaultValue={query} />
        </label>{' '}
        <button type="submit" className="export-dialog-button">
          {error ? 'Retry' : 'Search'}
        </button>
      </form>
    );
  if (!result || stale) return <div role="status">Searching saved fixes…</div>;
  const terms = result.terms?.join(' ') || query;
  return (
    <div style={panel} role="status">
      {!result.matches.length && <strong style={{ color: 'var(--fg1)' }}>No saved fix matches this error</strong>}
      <div>
        Searched {result.searched} {result.searched === 1 ? 'fix' : 'fixes'} saved for <code>{result.directory}</code>{' '}
        or its parents for <code>{terms}</code>.
      </div>
      {result.matches.map((note) => (
        <div key={note.id} style={{ margin: '8px 0' }}>
          <strong style={{ color: 'var(--fg1)' }}>{note.problem}</strong>
          <div style={{ whiteSpace: 'pre-wrap' }}>{note.fix}</div>
          <FixLinks note={note} session={session} call={call} />
        </div>
      ))}
      {!result.matches.length && 'Once it’s solved, choose Save fix on the result that fixed it. '}
      <MemoryLink session={session} search={terms} call={call}>
        Search all directories
      </MemoryLink>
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
  const [mode, setMode] = useState<'find' | 'save' | null>(null);
  const [saved, setSaved] = useState(false);
  const [directory, setDirectory] = useState('');
  const [scopeError, setScopeError] = useState('');
  const checkScope = mode === 'save' && !!row.directory;
  useEffect(() => {
    if (!checkScope) return;
    const controller = new AbortController();
    const source = { conversation_id: session.id, generation_id: call.genId, tool_call_id: call.id };
    memoryScope(source, controller.signal)
      .then(({ directory }) => {
        if (!controller.signal.aborted) setDirectory(directory);
      })
      .catch((e) => {
        if (!controller.signal.aborted)
          setScopeError(e instanceof Error ? e.message : 'Could not check the directory.');
      });
    return () => controller.abort();
  }, [checkScope, session.id, call.genId, call.id]);
  const saveButton = useRef<HTMLButtonElement>(null);
  const findButton = useRef<HTMLButtonElement>(null);
  const pending = useRef<AbortController | null>(null);
  useEffect(() => () => pending.current?.abort(), []);
  function close() {
    (mode === 'save' ? saveButton : findButton).current?.focus();
    setMode(null);
    setDirectory('');
    setScopeError('');
  }
  return (
    <div style={{ overflowWrap: 'anywhere' }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6, alignItems: 'center', marginBottom: 6 }}>
        {header}
        <div style={{ marginLeft: 'auto', display: 'flex', gap: 6 }}>
          {(['find', 'save'] as const).map((kind) => (
            <button
              type="button"
              key={kind}
              ref={kind === 'find' ? findButton : saveButton}
              aria-expanded={mode === kind}
              aria-disabled={mode === 'save' && !!row.directory}
              style={{ ...action, background: mode === kind ? 'var(--action-hover)' : 'transparent' }}
              onClick={() => {
                if (mode !== 'save' || !row.directory) setMode(mode === kind ? null : kind);
              }}
            >
              <Icon name={kind === 'find' ? 'search' : 'bookmark'} size={13} />
              {kind === 'find' ? 'Find fix' : 'Save fix'}
            </button>
          ))}
        </div>
      </div>
      {children}
      {row.retrieved.map((note) => (
        <div key={note.id} style={{ marginTop: 8, fontSize: 12, color: 'var(--fg1)' }}>
          {note.problem}
          {row.earlier.has(note) && (
            <div style={{ color: 'var(--fg2)' }}>This fix changed after the agent retrieved it.</div>
          )}
          <FixLinks note={note} session={session} call={call} />
        </div>
      ))}
      {saved && (
        <div role="status" style={{ color: 'var(--success-text)', fontSize: 12 }}>
          Fix saved to memory.
        </div>
      )}
      {mode &&
        (!row.directory ? (
          <div role="alert">The working directory was not recorded for this call.</div>
        ) : mode === 'find' ? (
          <Lookup session={session} call={call} directory={row.directory} />
        ) : !directory ? (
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
              directory={directory}
              initial={{ problem: errorLine(diagnosticText(row.previous?.result)), fix: command(call) }}
              hint="Review the problem and fix before sharing them with other agents."
              onCancel={close}
              onSave={async (text) => {
                const controller = new AbortController();
                pending.current = controller;
                await saveMemory(
                  { conversation_id: session.id, generation_id: call.genId, tool_call_id: call.id, directory },
                  text,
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
