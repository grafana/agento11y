import type { CSSProperties, ReactNode } from 'react';
import { useEffect, useRef, useState } from 'react';
import { formatAgo } from './formatters';
import { changeMemory, type MemoryList, type MemoryNote, type MemorySource } from './memory-api';
import { MemoryEditor } from './memory-editor';
import { Notice, PageHero, PageShell, Select, Stack, SurfaceCard } from './notices';
import { conversationPath, isPlainLeftClick } from './routing';
import { settingsPath } from './settings-screen';
import { AgentPill, Icon } from './shell';

interface MemoryScreenProps {
  autoApprove: boolean;
  data: MemoryList | null;
  error: string | null;
  refresh: () => void;
  onOpenSource: (source: MemorySource) => void;
  onLabs: () => void;
  search: string;
  focusID: string;
}

interface MemoryFilters {
  search: string;
  directory: string;
  sort: string;
  expanded: boolean;
}

const PAGE_SIZE = 4;
const DAY = 86_400_000;
const mono = 'var(--fontFamilyMonospace)';
const divider = '1px solid var(--border-weak)';
const secondary: CSSProperties = { fontSize: 12, color: 'var(--fg2)' };
const textButton: CSSProperties = {
  padding: 0,
  border: 'none',
  background: 'transparent',
  color: 'var(--fg-link)',
  cursor: 'pointer',
  fontSize: 12,
};

// Capture can deliver evidence out of order. Use the same timestamp for the
// sort and the link, without reordering the receiver's array in place.
function lastRetrieval(note: MemoryNote) {
  return note.retrievals?.reduce<MemorySource | undefined>(
    (latest, source) => (!latest || Date.parse(source.at) > Date.parse(latest.at) ? source : latest),
    undefined,
  );
}

function savedMatches(saved: MemoryNote[], filters: MemoryFilters) {
  const terms = filters.search.toLowerCase().split(/\s+/).filter(Boolean);
  return saved
    .filter((note) => {
      if (filters.directory && note.directory !== filters.directory) return false;
      if (!terms.length) return true;
      const text = `${note.problem}\n${note.fix}`.toLowerCase();
      return terms.every((term) => text.includes(term));
    })
    .map((note) => ({
      note,
      retrieved: Date.parse(lastRetrieval(note)?.at || '') || 0,
      saved: Date.parse(note.approved_at || note.created_at),
    }))
    .sort((a, b) => (filters.sort === 'retrieved' && b.retrieved - a.retrieved) || b.saved - a.saved)
    .map(({ note }) => note);
}

function SectionHeading({ id, title, count }: { id: string; title: string; count: number }) {
  return (
    <Stack direction="row" gap={8} align="center" style={{ color: 'var(--fg2)', fontSize: 11 }}>
      <span style={{ width: 18, height: 2, borderRadius: 999, background: 'var(--brand-orange)' }} />
      <h2 id={id} tabIndex={-1} style={{ margin: 0, fontSize: 11, letterSpacing: '.08em', textTransform: 'uppercase' }}>
        {title}
      </h2>
      <span style={{ fontFamily: mono, color: id === 'memory-pending' ? 'var(--brand-orange-text)' : undefined }}>
        {count}
      </span>
    </Stack>
  );
}

function SavedFilters({
  filters,
  directories,
  update,
}: {
  filters: MemoryFilters;
  directories: string[];
  update: (next: Partial<MemoryFilters>) => void;
}) {
  return (
    <Stack direction="row" wrap="wrap" gap={8}>
      <label className="tools-search" style={{ flex: '1 1 260px', minWidth: 0 }}>
        <Icon name="search" size={14} />
        <span className="sr-only">Search memories</span>
        <input
          id="memory-search"
          type="search"
          placeholder="Search problems and fixes"
          autoComplete="off"
          value={filters.search}
          onChange={(event) => update({ search: event.target.value })}
        />
      </label>
      <Select
        title={filters.directory || 'Filter by directory'}
        icon="folder"
        trigger={{ minHeight: 34, height: 'auto', maxWidth: 'min(320px, 100vw - 56px)' }}
        menu={{ maxWidth: '100%' }}
        value={filters.directory}
        options={[
          { value: '', label: 'All directories' },
          ...directories.map((path) => ({
            value: path,
            label: <span style={{ whiteSpace: 'normal', overflowWrap: 'anywhere' }}>{path}</span>,
          })),
        ]}
        onChange={(directory) => update({ directory })}
      />
      <Select
        title="Sort memories"
        icon="sortlines"
        value={filters.sort}
        options={[
          { value: 'retrieved', label: 'Recently retrieved' },
          { value: 'saved', label: 'Recently saved' },
        ]}
        onChange={(sort) => update({ sort })}
      />
    </Stack>
  );
}

// Preserve the text under review. Only inline code gets formatting; agent
// suggestions can't introduce their own links, images or markup.
function FixText({ text }: { text: string }) {
  const parts: ReactNode[] = [];
  let start = 0;
  for (const match of text.matchAll(/`([^`\n]+)`/g)) {
    parts.push(text.slice(start, match.index), <code key={match.index}>{match[1]}</code>);
    start = match.index + match[0].length;
  }
  return (
    <div className="sigil-md" style={{ fontSize: 13, lineHeight: 1.55, whiteSpace: 'pre-wrap' }}>
      <p>
        {parts}
        {text.slice(start)}
      </p>
    </div>
  );
}

function SourceLink({
  source,
  open,
  children,
  style,
}: {
  source: MemorySource;
  open: (source: MemorySource) => void;
  children: ReactNode;
  style?: CSSProperties;
}) {
  if (!source.generation_id || !source.conversation_id)
    return <span style={secondary}>Original session unavailable</span>;
  return (
    <a
      href={conversationPath(source.conversation_id, source.generation_id)}
      style={{ color: 'var(--fg-link)', ...style }}
      title={source.conversation_id}
      onClick={(event) => {
        if (!isPlainLeftClick(event)) return;
        event.preventDefault();
        open(source);
      }}
    >
      {children}
    </a>
  );
}

function SavedInfo({ note, days, open }: { note: MemoryNote; days: number; open: (source: MemorySource) => void }) {
  const latest = lastRetrieval(note);
  const count = note.retrievals?.length ?? 0;
  return (
    <>
      <Stack
        direction="row"
        wrap="wrap"
        gap="2px 8px"
        style={{ ...secondary, fontFamily: mono, fontSize: 11.5, marginTop: 2 }}
      >
        <span style={{ color: 'var(--fg2)' }}>{note.directory}</span>
        <span aria-hidden="true">·</span>
        <span>Saved {formatAgo(note.approved_at || note.created_at, Date.now())}</span>
        <span aria-hidden="true">·</span>
        <time
          dateTime={note.expires_at}
          title={new Date(note.expires_at).toLocaleString()}
          style={{ color: days <= 7 ? 'var(--warning-text)' : undefined }}
        >
          {days <= 0 ? 'Expired' : `Expires in ${days} ${days === 1 ? 'day' : 'days'}`}
        </time>
      </Stack>
      <Stack direction="row" wrap="wrap" align="center" gap="4px 8px" style={secondary}>
        <span>
          {note.kind === 'manual_save'
            ? `Saved by you from a ${note.source.agent} session`
            : `Suggested by ${note.source.agent}, ${note.auto_approved ? 'approved automatically' : 'approved by you'}`}
        </span>
        <span aria-hidden="true">·</span>
        {latest ? (
          <SourceLink
            source={latest}
            open={open}
            style={{ display: 'inline-flex', alignItems: 'center', gap: 5, color: 'var(--success-text)' }}
          >
            <Icon name="check" size={12} />
            {count > 1 ? `Retrieved ${count} times, last by` : 'Retrieved by'} {latest.agent}{' '}
            {formatAgo(latest.at, Date.now())}
            {latest.earlier_version && ', before an edit'}
          </SourceLink>
        ) : (
          <span>Not retrieved yet</span>
        )}
      </Stack>
    </>
  );
}

function MemoryHelp({ path, onLabs }: Pick<MemoryScreenProps, 'onLabs'> & { path: string }) {
  const items = [
    {
      icon: 'box',
      title: 'Stored on this machine',
      body: (
        <>
          In <code style={{ fontFamily: mono, color: 'var(--fg2)' }}>{path}</code>.
        </>
      ),
    },
    {
      icon: 'folder',
      title: 'Scoped to a directory',
      body: 'Claude Code and Codex can retrieve fixes saved for their working directory or a folder above it. Searching here does not change that scope.',
    },
    {
      icon: 'swap',
      title: 'Sent to the agent’s model',
      body: 'Retrieved text goes to the model provider. Full capture, Cloud guards and later history imports can send transcript copies to Grafana Cloud. Deleting a memory does not delete those copies.',
    },
    {
      icon: 'clock',
      title: 'Gone after 90 days',
      body: 'Renew a saved fix in its last 7 days to keep it for 90 days from now, or delete it at any time.',
    },
  ];
  return (
    <SurfaceCard as="aside" aria-label="How memory works" style={{ flex: '1 1 300px', minWidth: 0, padding: 18 }}>
      <Stack gap={16}>
        <h2
          style={{
            margin: 0,
            font: `10px ${mono}`,
            letterSpacing: '.1em',
            color: 'var(--fg2)',
            textTransform: 'uppercase',
          }}
        >
          How memory works
        </h2>
        {items.map(({ icon, title, body }) => (
          <Stack key={icon} direction="row" gap={10} align="flex-start">
            <Icon
              name={icon}
              size={26}
              style={{ padding: 6, background: 'var(--settings-icon-bg)', borderRadius: 2, color: 'var(--fg2)' }}
            />
            <div style={{ minWidth: 0 }}>
              <div style={{ fontSize: 13, fontWeight: 500 }}>{title}</div>
              <div style={{ ...secondary, marginTop: 2, lineHeight: 1.5 }}>{body}</div>
            </div>
          </Stack>
        ))}
        <div style={{ paddingTop: 12, borderTop: divider, fontSize: 12 }}>
          <a
            href={settingsPath('labs')}
            style={{ color: 'var(--fg-link)' }}
            onClick={(event) => {
              if (!isPlainLeftClick(event)) return;
              event.preventDefault();
              onLabs();
            }}
          >
            Memory settings
          </a>
        </div>
      </Stack>
    </SurfaceCard>
  );
}

export function MemoryScreen({
  autoApprove,
  data,
  error,
  refresh,
  onOpenSource,
  onLabs,
  search,
  focusID,
}: MemoryScreenProps) {
  const [filters, setFilters] = useState<MemoryFilters>(
    () =>
      window.history.state?.memoryFilters ?? {
        search: focusID ? '' : search,
        directory: '',
        sort: 'retrieved',
        expanded: !!focusID,
      },
  );
  const [editing, setEditing] = useState<MemoryNote | null>(null);
  const [busy, setBusy] = useState('');
  const [failure, setFailure] = useState('');
  const [target, setTarget] = useState(() => {
    if (window.history.state?.memoryReturn) return String(window.history.state.memoryReturn);
    if (window.history.state?.memoryFilters) return '';
    if (focusID) return `memory-${focusID}`;
    return search ? 'memory-search' : '';
  });
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);
  useEffect(() => {
    if (!data || !target) return;
    const el = document.getElementById(target);
    // The cached list can predate the fix that opened this page.
    if (!el && target === `memory-${focusID}`) return;
    el?.focus();
    el?.scrollIntoView?.({ block: 'nearest' });
    setTarget('');
  }, [data, target, focusID]);

  function update(patch: Partial<MemoryFilters>) {
    setTarget('');
    const next = { ...filters, expanded: false, ...patch };
    setFilters(next);
    window.history.replaceState({ ...window.history.state, memoryFilters: next, memoryReturn: '' }, '');
  }

  async function act(note: MemoryNote, action: 'approve' | 'dismiss' | 'renew' | 'delete') {
    setBusy(note.id);
    setFailure('');
    try {
      await changeMemory(note, action);
      setTarget(action === 'renew' ? `memory-${note.id}` : `memory-${note.status}`);
    } catch (err) {
      setFailure(err instanceof Error ? err.message : 'Could not change this memory. Try again.');
      setTarget('memory-error');
    } finally {
      setBusy('');
      if (mounted.current) refresh();
    }
  }

  // Keep the original revision and the mounted form even if another viewer
  // edits, approves or removes the note, or a poll changes the top four.
  const notes = data?.notes ?? [];
  const conflict = editing && notes.find((note) => note.id === editing.id)?.revision !== editing.revision;
  const rows = conflict ? [...notes.filter((note) => note.id !== editing.id), editing] : notes;
  const pending = rows
    .filter((note) => note.status === 'pending')
    .sort((a, b) => Date.parse(b.created_at) - Date.parse(a.created_at));
  const saved = rows.filter((note) => note.status === 'saved');
  const directories = new Set(saved.map((note) => note.directory));
  if (filters.directory) directories.add(filters.directory);
  const matches = savedMatches(saved, filters);
  const page = filters.expanded ? matches : matches.slice(0, PAGE_SIZE);
  const visible =
    editing?.status === 'saved' && !page.some((note) => note.id === editing.id) ? [...page, editing] : page;

  function renderNote(note: MemoryNote, index: number) {
    const proposal = note.status === 'pending';
    const disabled = !!busy || !!editing;
    const days = Math.ceil((Date.parse(note.expires_at) - Date.now()) / DAY);
    const open = (source: MemorySource) => {
      window.history.replaceState(
        { ...window.history.state, memoryFilters: filters, memoryReturn: `memory-${note.id}` },
        '',
      );
      onOpenSource(source);
    };
    const close = () => {
      setEditing(null);
      setTarget(`memory-edit-${note.id}`);
    };
    const edit = (
      <button
        type="button"
        id={`memory-edit-${note.id}`}
        disabled={disabled}
        className={proposal ? 'export-dialog-button' : undefined}
        style={proposal ? undefined : { ...textButton, color: 'var(--fg2)' }}
        onClick={() => {
          setFailure('');
          setEditing(note);
        }}
      >
        Edit
      </button>
    );
    const article = (
      <Stack
        key={note.id}
        as="article"
        gap={proposal ? 10 : 6}
        id={`memory-${note.id}`}
        tabIndex={-1}
        aria-label={note.problem}
        aria-busy={busy === note.id}
        style={{ padding: '16px 18px', borderTop: !proposal && index ? divider : undefined, outlineOffset: -2 }}
      >
        {editing?.id === note.id ? (
          <>
            {conflict && (
              <div role="status" style={{ color: 'var(--warning-text)' }}>
                This memory changed or expired. Copy your edits before canceling to review the latest version.
              </div>
            )}
            <MemoryEditor
              initial={editing}
              directory={editing.directory}
              hint={
                proposal
                  ? 'Saving changes does not approve this suggestion.'
                  : 'Editing does not extend the expiry date.'
              }
              onCancel={close}
              onSave={async (text) => {
                try {
                  await changeMemory(editing, 'edit', text);
                  close();
                } finally {
                  if (mounted.current) refresh();
                }
              }}
            />
          </>
        ) : (
          <>
            {proposal && (
              <Stack direction="row" wrap="wrap" align="center" gap={10} style={secondary}>
                <AgentPill name={note.source.agent} />
                <span>
                  suggested {formatAgo(note.created_at, Date.now())}
                  {note.source.generation_id && ' in'}
                </span>
                <SourceLink
                  source={note.source}
                  open={open}
                  style={{ color: 'var(--fg2)', fontFamily: mono, fontSize: 11.5 }}
                >
                  {note.source.conversation_id}
                </SourceLink>
                <Stack
                  direction="row"
                  align="center"
                  gap={6}
                  style={{ marginLeft: 'auto', color: 'var(--fg2)', fontFamily: mono, fontSize: 11.5 }}
                >
                  <Icon name="folder" size={12} />
                  {note.directory}
                </Stack>
              </Stack>
            )}
            <h3
              style={{
                margin: 0,
                fontSize: proposal ? 15 : 14,
                fontWeight: proposal ? 600 : 500,
                color: 'var(--fg-max)',
                whiteSpace: 'pre-wrap',
              }}
            >
              {note.problem}
            </h3>
            <FixText text={note.fix} />
            {proposal ? (
              <Stack direction="row" wrap="wrap" align="center" gap={8} style={{ marginTop: 4 }}>
                <button
                  type="button"
                  className="export-dialog-button export-dialog-primary"
                  aria-describedby="memory-approval-scope"
                  disabled={disabled}
                  onClick={() => act(note, 'approve')}
                >
                  Approve
                </button>
                {edit}
                <button
                  type="button"
                  className="export-dialog-close"
                  disabled={disabled}
                  onClick={() => act(note, 'dismiss')}
                >
                  Dismiss
                </button>
                <span style={{ ...secondary, marginLeft: 'auto' }}>Approving keeps it for 90 days.</span>
              </Stack>
            ) : (
              <>
                <SavedInfo note={note} days={days} open={open} />
                <Stack direction="row" wrap="wrap" align="center" gap="4px 14px" style={{ fontSize: 12, marginTop: 4 }}>
                  {days > 0 && days <= 7 && (
                    <button
                      type="button"
                      className="export-dialog-button"
                      style={{ height: 26, padding: '0 9px' }}
                      disabled={disabled}
                      onClick={() => act(note, 'renew')}
                    >
                      <Icon name="refresh" size={12} /> Keep 90 more days
                    </button>
                  )}
                  <SourceLink source={note.source} open={open}>
                    View original session
                  </SourceLink>
                  {edit}
                  <button
                    type="button"
                    disabled={disabled}
                    style={{ ...textButton, color: 'var(--error-text)' }}
                    onClick={() => act(note, 'delete')}
                  >
                    Delete
                  </button>
                </Stack>
              </>
            )}
          </>
        )}
      </Stack>
    );
    return proposal ? <SurfaceCard key={note.id}>{article}</SurfaceCard> : article;
  }

  return (
    <PageShell style={{ overflowWrap: 'anywhere' }}>
      <PageHero
        title="Memory"
        desc="Fixes your coding agents can reuse, kept on this machine"
        descStyle={{ whiteSpace: 'normal' }}
        stats={[
          { label: 'Pending', value: data?.pending ?? '–', tone: 'var(--brand-orange-text)' },
          { label: 'Saved', value: data?.saved ?? '–' },
          { label: 'Kept for', value: '90 days' },
        ]}
      />
      {(error || failure) && (
        <div id="memory-error" tabIndex={-1} role="alert" style={{ marginBottom: 16 }}>
          <Notice kind="error" title={failure || error}>
            {failure && error && <div>{error}</div>}
            <button
              type="button"
              className="export-dialog-button"
              onClick={() => {
                setFailure('');
                refresh();
              }}
            >
              {failure ? 'Refresh memories' : 'Retry'}
            </button>
          </Notice>
        </div>
      )}
      {!data && !error && <div role="status">Loading memories…</div>}
      {data && (
        <Stack direction="row" wrap="wrap" gap={24} align="flex-start">
          <Stack gap={32} style={{ flex: '999 1 560px', minWidth: 0 }}>
            {focusID && !notes.some((note) => note.id === focusID) && (
              <Notice kind="warning">This memory is no longer available.</Notice>
            )}
            <Stack as="section" aria-labelledby="memory-pending" gap={12}>
              <SectionHeading id="memory-pending" title="Pending review" count={data.pending} />
              {pending.length ? (
                <>
                  <div id="memory-approval-scope" style={{ ...secondary, fontSize: 12.5 }}>
                    Agents suggested these while they worked. Approve one to make it available to agents in its
                    directory and subdirectories.
                  </div>
                  {pending.map(renderNote)}
                </>
              ) : (
                <Notice title="Nothing pending review">
                  {autoApprove
                    ? 'Memory saves new suggestions automatically.'
                    : notes.length
                      ? 'New suggestions from agents will appear here.'
                      : 'Start a local Claude Code or Codex session with agento11y. Agents can suggest fixes here for you to review.'}
                </Notice>
              )}
            </Stack>
            <Stack as="section" aria-labelledby="memory-saved" gap={12}>
              <SectionHeading id="memory-saved" title="Saved memories" count={data.saved} />
              <SavedFilters filters={filters} directories={[...directories].sort()} update={update} />
              {visible.length ? (
                <SurfaceCard>
                  {visible.map(renderNote)}
                  {matches.length > PAGE_SIZE && (
                    <Stack
                      direction="row"
                      justify="space-between"
                      align="center"
                      gap={12}
                      style={{ ...secondary, padding: '10px 18px', borderTop: divider }}
                    >
                      <span style={{ fontFamily: mono, fontSize: 11.5 }}>
                        Showing {page.length} of {matches.length}
                      </span>
                      <button
                        type="button"
                        style={textButton}
                        onClick={() => {
                          update({ expanded: !filters.expanded });
                          const next = matches[PAGE_SIZE];
                          if (!filters.expanded && next) setTarget(`memory-${next.id}`);
                        }}
                      >
                        {filters.expanded ? 'Show fewer' : 'Show all'}
                      </button>
                    </Stack>
                  )}
                </SurfaceCard>
              ) : filters.search || filters.directory ? (
                <Notice title="No matching memories">
                  <button
                    type="button"
                    style={textButton}
                    onClick={() => {
                      update({ directory: '', search: '' });
                      setTarget('memory-search');
                    }}
                  >
                    Clear filters
                  </button>
                </Notice>
              ) : (
                <Notice title="No saved memories yet">
                  {autoApprove
                    ? 'Start a local Claude Code or Codex session with agento11y, or choose Save fix on a tool result.'
                    : 'Approve a suggestion or choose Save fix on a tool result in a session.'}
                </Notice>
              )}
            </Stack>
          </Stack>
          <MemoryHelp path={data.path} onLabs={onLabs} />
        </Stack>
      )}
    </PageShell>
  );
}
