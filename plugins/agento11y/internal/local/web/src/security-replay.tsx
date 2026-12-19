import { useEffect, useLayoutEffect, useRef, useState } from 'react';
import { ReplayReviewDialog } from './guard-replay-dialogs';
import { ReplayResults } from './guard-replay-results';
import { type ReplaySave, sameScope, toggleSelection, useReplay } from './guard-replay-state';
import { Notice, PageHero, PageShell, PillToggle, SurfaceCard } from './notices';
import { isPlainLeftClick, type OpenTarget } from './routing';
import type { ReplayApply, ReplayFacet } from './types';

interface SecurityReplayProps {
  active?: boolean;
  onSaveStatus?: (status: ReplaySave) => void;
  onApply?: (request: ReplayApply) => Promise<void>;
  writesBlocked?: boolean;
  onOpenSecurity?: () => void;
  onOpenConversation?: (c: OpenTarget) => void;
}

type ReplayState = ReturnType<typeof useReplay>;

function Facets({
  label,
  options,
  selected,
  onChange,
}: {
  label: string;
  options: ReplayFacet[];
  selected: string[];
  onChange: (ids: string[]) => void;
}) {
  return (
    <details className="gr-select">
      <summary>
        {label}:{' '}
        {selected.length
          ? options
              .filter((item) => selected.includes(item.id))
              .map((item) => item.label)
              .join(', ')
          : 'All'}
      </summary>
      <fieldset>
        <legend>{label}</legend>
        {!options.length && 'No recorded calls in this range.'}
        {options.map((item) => (
          <label key={item.id}>
            <input
              type="checkbox"
              checked={selected.includes(item.id)}
              onChange={() => onChange(toggleSelection(selected, item.id))}
            />
            {item.label}
          </label>
        ))}
        {selected.length > 0 && (
          <button className="gr-link" type="button" onClick={() => onChange([])}>
            Clear selection
          </button>
        )}
      </fieldset>
    </details>
  );
}

function ScopePicker({ state }: { state: ReplayState }) {
  const { scope, scopeInfo, loading, select, scopeError } = state;
  if (!scope || !scopeInfo) return null;
  const { coverage, limits, preparing, preparationError } = scopeInfo;
  const counting = !sameScope(scope, scopeInfo.scope) || (loading && !preparing);
  const before = new Date(scope.before);
  const since = new Date(before.getTime() - scope.days * 86400000);
  return (
    <div className="gr-stack">
      <div>Time range</div>
      <div>
        <PillToggle
          options={[7, 30, 90].map((days) => ({ label: `${days} days`, value: String(days) }))}
          value={String(scope.days)}
          onChange={(value) => select({ ...scope, days: Number(value), projects: [], agents: [] })}
        />
      </div>
      <Facets
        label="Projects"
        options={coverage.projects}
        selected={scope.projects}
        onChange={(projects) => select({ ...scope, projects })}
      />
      <Facets
        label="Coding agents"
        options={coverage.agents}
        selected={scope.agents}
        onChange={(agents) => select({ ...scope, agents })}
      />
      <div role="status" className="gr-caption">
        {scopeError?.message ||
          preparationError ||
          (counting ? (
            'Counting calls…'
          ) : (
            <>
              {preparing && <div>Preparing recorded calls. You can edit guard packs while you wait.</div>}
              {(!preparing || coverage.calls > 0) && (
                <>
                  {coverage.calls.toLocaleString()} recorded tool calls in {coverage.sessions.toLocaleString()}{' '}
                  sessions, {since.toLocaleDateString()} to {before.toLocaleString()}.
                </>
              )}
              {(coverage.unreadable > 0 || coverage.unplaced > 0) && (
                <div>
                  Across local history: {coverage.unreadable} unreadable records and {coverage.unplaced} generations
                  without a timestamp.
                </div>
              )}
              {coverage.calls > limits.calls &&
                ` Choose a narrower scope to replay at most ${limits.calls.toLocaleString()} calls.`}
            </>
          ))}
      </div>
    </div>
  );
}

function PackEditor({ state }: { state: ReplayState }) {
  const { baseline, draft, editPack, toggleCommand, run, scope } = state;
  if (!baseline) return null;
  const edits = Object.keys(draft.edits).length;
  const showCounts = run && !run.invalidated && scope && sameScope(run.scope, scope);
  return (
    <div className="gr-stack gr-packs">
      <div className="gr-split">
        <h3>Guard packs</h3>
        <span className="gr-caption">{edits} changed</span>
      </div>
      {!baseline.enabled && (
        <>
          <div className="gr-caption">
            Current: Guards off. Newly launched agents pass calls through unchecked. Selecting a pack previews enabling
            guards, including existing rules.
          </div>
          <label>
            <input type="checkbox" checked={draft.enabled} onChange={(e) => state.preview(e.target.checked)} />
            Preview enabling guards
          </label>
        </>
      )}
      {baseline.packs.map((pack) => {
        const edit = draft.edits[pack.id];
        const selected = edit ?? pack;
        const commands = baseline.commands[pack.id];
        return (
          <div key={pack.id}>
            <div className="gr-split">
              <label>
                <input
                  type="checkbox"
                  checked={selected.enabled}
                  disabled={pack.readOnly}
                  onChange={(e) => editPack(pack, { enabled: e.target.checked })}
                />
                {pack.title}
              </label>
              {edit && (
                <span className="gr-edit">{!edit.enabled ? 'Removed' : pack.enabled ? 'Adjusted' : 'Added'}</span>
              )}
            </div>
            <div className="gr-caption gr-indent">
              {pack.id === 'high_risk_prompt_triage' ? 'Prompt checks only, not tested here.' : pack.description}
              {pack.readOnly && ' Read-only. Check the definition in guards.toml.'}
            </div>
            {selected.enabled && !pack.readOnly && commands && (
              <details className="gr-commands" open={!!selected.excluded?.length || !!edit}>
                <summary>
                  {commands.length} commands{selected.excluded?.length ? ` · ${selected.excluded.length} excluded` : ''}
                </summary>
                {commands.map((command) => (
                  <div className="gr-split" key={command.id}>
                    <label>
                      <input
                        type="checkbox"
                        checked={!selected.excluded?.includes(command.id)}
                        onChange={() => toggleCommand(pack.id, command.id)}
                      />
                      {command.label}
                    </label>
                    {showCounts && <span>{run.stats.commands[`${pack.id}:${command.id}`]?.calls ?? 0} calls</span>}
                  </div>
                ))}
              </details>
            )}
          </div>
        );
      })}
      <div className="gr-caption">
        Command counts can overlap. Excluding a command removes only that check. Other rules can still block it.
      </div>
    </div>
  );
}

export function ReplaySaveNotice({ status, dismiss }: { status: ReplaySave; dismiss: () => void }) {
  const notice = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (status) notice.current?.focus();
  }, [status]);
  if (!status || status === 'pending') return null;
  return (
    <div ref={notice} tabIndex={-1} role="status" style={{ marginTop: 16, scrollMarginTop: 100 }}>
      <Notice
        kind={status.success ? 'info' : 'error'}
        title={status.success ? 'Guards applied' : 'Check your guard settings'}
      >
        {status.message}{' '}
        <button type="button" className="gr-link" onClick={dismiss}>
          Dismiss
        </button>
      </Notice>
    </div>
  );
}

export function SecurityReplay({
  active = true,
  onSaveStatus,
  onOpenSecurity,
  onOpenConversation,
  onApply,
  writesBlocked,
}: SecurityReplayProps) {
  const [reviewing, setReviewing] = useState(false);
  const [seed] = useState(() => new URLSearchParams(location.search).get('pack'));
  const [notice, setNotice] = useState<ReplaySave>();
  const state = useReplay(seed, onSaveStatus ?? setNotice);
  const { baseline, scopeInfo, run, loading, scopeError, error, ready, running, stale, expired, number } = state;
  const count = scopeInfo?.coverage.calls ?? 0;
  const overLimit = scopeInfo && count > scopeInfo.limits.calls;
  useLayoutEffect(() => {
    if (!active) setReviewing(false);
  }, [active]);
  return (
    <PageShell maxWidth={1400}>
      <nav className="gr-crumb" aria-label="Breadcrumb">
        <a
          href="/security"
          onClick={(e) => {
            if (onOpenSecurity && isPlainLeftClick(e)) {
              e.preventDefault();
              onOpenSecurity();
            }
          }}
        >
          Security
        </a>{' '}
        / Guard Replay
      </nav>
      <PageHero
        title="Guard Replay"
        desc="Try local guards against recorded tool calls before you turn them on."
        descStyle={{ whiteSpace: 'normal' }}
      />
      <Notice title="Replay only. Nothing runs, nothing is blocked, nothing changes.">
        Replay includes calls that agents may never have checked live. Cloud rules aren’t replayed. They can still
        affect live calls.
      </Notice>
      <ReplaySaveNotice status={notice} dismiss={() => setNotice(undefined)} />
      {reviewing && baseline && state.scope && onApply && (
        <ReplayReviewDialog
          baseline={baseline}
          draft={state.draft}
          scope={state.scope}
          run={run ?? null}
          stale={stale}
          reason={writesBlocked && !state.saving ? 'Wait for Settings to finish saving.' : state.reviewReason}
          saving={state.saving}
          onClose={() => setReviewing(false)}
          onApply={async (confirmations) => {
            if (writesBlocked) return;
            await state.apply(confirmations, onApply);
            setReviewing(false);
          }}
        />
      )}
      {!baseline &&
        (loading ? (
          <p role="status">Loading Guard Replay…</p>
        ) : (
          <Notice kind="error" title="Cannot load Guard Replay">
            {scopeError?.message}{' '}
            <button type="button" className="gr-link" onClick={state.reset}>
              Retry
            </button>
          </Notice>
        ))}
      {baseline && (
        <div className="gr-workspace">
          <SurfaceCard className="gr-editor gr-stack" style={{ overflow: 'visible' }}>
            <div>
              <h2>Proposed configuration</h2>
              <div className="gr-caption">Edits stay here until you review and apply them.</div>
            </div>
            <ScopePicker state={state} />
            <PackEditor state={state} />
            <div className="gr-stack gr-actions">
              <div className="gr-split">
                <span className="gr-caption">
                  {!run ? 'Not replayed' : stale ? 'Results out of date' : `Replay ${number}`}
                </span>
                <button type="button" className="gr-link" onClick={state.undo}>
                  Undo edits
                </button>
              </div>
              {running ? (
                <button type="button" className="gr-action" onClick={state.cancel}>
                  Cancel replay
                </button>
              ) : (
                <button
                  type="button"
                  className="gr-action gr-primary"
                  disabled={!ready || count === 0 || overLimit}
                  onClick={state.execute}
                >
                  {stale ? 'Run replay' : 'Replay again'}
                </button>
              )}
              {onApply && (
                <button type="button" className="gr-action" disabled={running} onClick={() => setReviewing(true)}>
                  Review and apply
                </button>
              )}
            </div>
          </SurfaceCard>
          <div className="gr-stack gr-comparison">
            <div role="status">
              {running && 'Comparing recorded calls…'}
              {error && <Notice kind="error">{error}</Notice>}
              {((scopeError && !scopeError.retrying) || state.staleBaseline) && (
                <Notice kind="warning" title="Refresh the starting configuration">
                  {state.staleBaseline ? 'The local configuration changed.' : scopeError?.message}{' '}
                  <button type="button" className="gr-link" onClick={state.reset}>
                    Reload and discard edits
                  </button>
                </Notice>
              )}
              {run &&
                (stale ? (
                  <Notice kind="warning" title={expired ? 'Replay expired' : `Replay ${number} is out of date`}>
                    Run replay again before applying the draft.
                  </Notice>
                ) : (
                  <span className="gr-caption">
                    Replay {number} · {run.elapsedMs.toLocaleString()} ms
                    {number > 1 &&
                      !state.previous &&
                      ' · Scope or history changed. Previous results aren’t comparable.'}
                  </span>
                ))}
            </div>
            {!run && ready && !overLimit && (
              <Notice title={count ? 'Run your first replay' : 'No recorded tool calls'}>
                {count
                  ? 'Choose the guard packs to compare, then run replay.'
                  : 'Try a different time range or clear the filters.'}
              </Notice>
            )}
            {run && (
              <div style={{ opacity: stale ? 0.72 : 1 }}>
                <ReplayResults
                  active={active}
                  previousNumber={number - 1}
                  run={run}
                  previous={state.previous}
                  baseline={baseline}
                  stale={stale}
                  onExclude={state.toggleCommand}
                  onExpired={state.expire}
                  onOpenConversation={onOpenConversation}
                />
              </div>
            )}
          </div>
        </div>
      )}
    </PageShell>
  );
}
