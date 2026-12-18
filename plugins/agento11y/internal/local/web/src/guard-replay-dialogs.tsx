import { type ReactNode, useId, useLayoutEffect, useRef, useState } from 'react';
import { formatInteger } from './formatters';
import { sameScope } from './guard-replay-state';
import { Notice, PillToggle, Stack, SurfaceCard } from './notices';
import { conversationPath, isPlainLeftClick, type OpenTarget } from './routing';
import { Badge, Icon } from './shell';
import type {
  ReplayBaseline,
  ReplayConfirmations,
  ReplayCoverage,
  ReplayDecision,
  ReplayDetail,
  ReplayDraft,
  ReplayOutcome,
  ReplayReview,
  ReplayRow,
  ReplayRun,
  ReplayScope,
} from './types';

interface ReplayDialogProps {
  title: string;
  desc?: ReactNode;
  drawer?: boolean;
  children: ReactNode;
  onClose: () => void;
}

export function ReplayDialog({ title, desc, drawer, children, onClose }: ReplayDialogProps) {
  const titleId = useId();
  const dialogRef = useRef<HTMLDialogElement>(null);
  const closeRef = useRef<HTMLButtonElement>(null);
  useLayoutEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    const opener = document.activeElement;
    dialog.showModal();
    closeRef.current?.focus();
    return () => {
      dialog.close();
      if (opener instanceof HTMLElement && !opener.closest('[hidden]')) opener.focus({ preventScroll: true });
    };
  }, []);

  return (
    <dialog
      ref={dialogRef}
      className={`gr-dialog${drawer ? ' gr-drawer' : ''}`}
      aria-labelledby={titleId}
      aria-modal="true"
      onCancel={(event) => {
        event.preventDefault();
        onClose();
      }}
      onClick={(event) => {
        if (event.target === event.currentTarget) onClose();
      }}
      onKeyDown={(event) => {
        event.stopPropagation();
        if (event.key === 'Escape') {
          event.preventDefault();
          onClose();
        }
        if (event.key !== 'Tab') return;
        const controls = event.currentTarget.querySelectorAll<HTMLElement>(
          'button:enabled, a[href], input:enabled, select:enabled, textarea:enabled, summary, [tabindex="0"]',
        );
        const first = controls[0];
        const last = controls[controls.length - 1];
        if (event.target === (event.shiftKey ? first : last)) {
          event.preventDefault();
          (event.shiftKey ? last : first)?.focus();
        }
      }}
    >
      <div className="gr-dialog-content">
        <header>
          <div>
            <h2 id={titleId}>{title}</h2>
            {desc && <div className="gr-caption">{desc}</div>}
          </div>
          <button type="button" className="gr-icon-btn" ref={closeRef} aria-label="Close" onClick={onClose}>
            <Icon name="close" />
          </button>
        </header>
        <div className="gr-dialog-body">{children}</div>
      </div>
    </dialog>
  );
}

export const outcomeLabels: Record<ReplayOutcome, string> = {
  allowed: 'Allowed',
  blocked: 'Blocked',
  redacted: 'Redacted',
  unknown: 'Could not evaluate',
};

export function ReplayBadge({ outcome }: { outcome: ReplayOutcome }) {
  const tone = outcome === 'blocked' ? 'error' : outcome === 'redacted' ? 'purple' : 'neutral';
  return <Badge tone={tone}>{outcomeLabels[outcome]}</Badge>;
}

export function replayPack(baseline: ReplayBaseline, guard: string) {
  return baseline.packs.find((pack) => `pack.${pack.id}` === guard && !pack.readOnly);
}

export function replayMatch(baseline: ReplayBaseline, row: ReplayRow) {
  const pack = replayPack(baseline, row.guard);
  const command = pack && baseline.commands[pack.id]?.find((item) => item.id === row.command);
  return { pack, command, title: pack?.title || row.guard || 'Custom rule' };
}

export function countLabel(n: number, unit: string) {
  return `${formatInteger(n)} ${unit}${n === 1 ? '' : 's'}`;
}

export function callTime(at: string) {
  return new Date(at).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
}

interface ReplayReviewDialogProps {
  baseline: ReplayBaseline;
  draft: ReplayDraft;
  scope: ReplayScope;
  run: ReplayRun | null;
  stale: boolean;
  reason: string;
  saving: boolean;
  onClose: () => void;
  onApply: (confirmations: ReplayConfirmations) => void;
}

function reviewScope(scope: ReplayScope, coverage: ReplayCoverage) {
  const labels = (key: 'projects' | 'agents') => {
    const ids = scope[key];
    if (!ids.length) return `All ${key}`;
    const available = new Map(coverage[key].map((item) => [item.id, item.label]));
    const names = ids.map((id) => available.get(id) ?? 'Label unavailable');
    return `${key === 'projects' ? 'Projects' : 'Agents'}: ${names.join(', ')}`;
  };
  return `${scope.days} days before ${new Date(scope.before).toLocaleString()} · ${labels('projects')} · ${labels('agents')}`;
}

function ReviewChanges({ baseline, draft }: Pick<ReplayReviewDialogProps, 'baseline' | 'draft'>) {
  const { packs, commands } = baseline;
  const unchanged = packs.filter((pack) => !draft.edits[pack.id]);
  const names = (pack: string, ids: string[]) =>
    ids.map((id) => commands[pack]?.find((command) => command.id === id)?.label ?? id).join('; ');
  const active = unchanged
    .filter((pack) => pack.enabled)
    .map((pack) => (pack.excluded?.length ? `${pack.title} (excluding ${names(pack.id, pack.excluded)})` : pack.title));
  const inactive = unchanged.filter((pack) => !pack.enabled).map((pack) => pack.title);
  return (
    <SurfaceCard as="section" className="gr-result-card">
      <Stack gap={8}>
        <h3>Changes to your active guards</h3>
        {!baseline.enabled && <strong>{draft.enabled ? 'Guards off → Guards on' : 'Guards stay off'}</strong>}
        {packs.map((pack) => {
          const edit = draft.edits[pack.id];
          if (!edit) return null;
          const excluded = edit.excluded ?? [];
          const previous = pack.excluded ?? [];
          const added = excluded.filter((id) => !previous.includes(id));
          const retained = excluded.filter((id) => previous.includes(id));
          const restored = previous.filter((id) => !excluded.includes(id));
          const total = commands[pack.id]?.length;
          return (
            <div key={pack.id}>
              <div className="gr-call-actions">
                <strong>
                  {!edit.enabled ? 'Removed' : pack.enabled ? 'Adjusted' : 'Added'}: {pack.title}
                </strong>
                {edit.enabled &&
                  (pack.kind === 'redact' ? <Badge tone="purple">Redact</Badge> : <Badge tone="error">Block</Badge>)}
                {edit.enabled && !!total && (
                  <span className="gr-caption">
                    {total - excluded.length} of {countLabel(total, 'command')}
                  </span>
                )}
                {pack.id === 'high_risk_prompt_triage' && <span>Prompt checks only, not tested here.</span>}
              </div>
              {added.length > 0 && <div>Excluded: {names(pack.id, added)}</div>}
              {retained.length > 0 && <div>Still excluded: {names(pack.id, retained)}</div>}
              {restored.length > 0 && (
                <div>
                  {edit.enabled ? 'Restored' : 'Previously excluded'}: {names(pack.id, restored)}
                </div>
              )}
            </div>
          );
        })}
        <div className="gr-caption">
          Unchanged: {active.join(', ') || 'None'}. Still off: {inactive.join(', ') || 'None'}.
          {Object.values(draft.edits).some((edit) => edit.excluded?.length) &&
            ' Other rules can still block excluded commands.'}
        </div>
      </Stack>
    </SurfaceCard>
  );
}

function ReviewImpact({ run, stale }: { run: ReplayRun; stale: boolean }) {
  const { coverage, stats } = run;
  const { changed, transitions } = stats;
  const evaluated = coverage.calls - stats.proposed.unknown;
  const outcomes = ['blocked', 'redacted', 'allowed'] as const;
  return (
    <SurfaceCard as="section" className="gr-result-card">
      <Stack gap={8}>
        <h3>{stale ? 'Impact from the last replay (stale)' : 'Expected impact'}</h3>
        <div className="gr-caption">{reviewScope(run.scope, coverage)}</div>
        <div>
          Evaluated {formatInteger(evaluated)} of {countLabel(coverage.calls, 'call')} in{' '}
          {countLabel(coverage.sessions, 'session')}. Could not evaluate: {formatInteger(stats.proposed.unknown)}.
          {(coverage.unreadable > 0 || coverage.unplaced > 0) && (
            <div>
              Across local history: {countLabel(coverage.unreadable, 'unreadable record')} and{' '}
              {countLabel(coverage.unplaced, 'generation')} without a timestamp.
            </div>
          )}
        </div>
        {evaluated > 0 && (
          <>
            <strong>
              {changed.calls
                ? `${countLabel(changed.calls, 'call')} with different decisions in ${countLabel(changed.sessions, 'session')}`
                : 'No decisions changed on the evaluated calls. Future calls can differ.'}
            </strong>
            <Stack direction="row" wrap="wrap" gap={12}>
              {outcomes.map((to) => {
                const sources = outcomes
                  .map((from) => ({ from, count: transitions[`${from}:${to}`] ?? 0 }))
                  .filter(({ count }) => count > 0);
                const total = sources.reduce((sum, { count }) => sum + count, 0);
                return (
                  <div key={to} style={{ flex: '1 1 144px' }}>
                    <div className="gr-values">
                      <strong>{formatInteger(total)}</strong>
                    </div>
                    Newly {to}
                    {sources.map(({ from, count }) => (
                      <div className="gr-caption" key={from}>
                        {outcomeLabels[from]} → {outcomeLabels[to]}: {formatInteger(count)}
                      </div>
                    ))}
                  </div>
                );
              })}
            </Stack>
          </>
        )}
      </Stack>
    </SurfaceCard>
  );
}

function ReviewActions({
  review,
  saving,
  onApply,
  onClose,
}: Pick<ReplayReviewDialogProps, 'saving' | 'onApply' | 'onClose'> & { review?: ReplayReview }) {
  const [confirmations, setConfirmations] = useState<ReplayConfirmations>({
    enableMaster: false,
    existingRules: false,
    newForwarding: false,
    promptChange: false,
  });
  const checks: [keyof ReplayConfirmations, string][] = [
    ['enableMaster', 'Enable guards on this machine'],
    ['existingRules', `Activate ${countLabel(review?.existingRules ?? 0, 'existing rule')}`],
    ['newForwarding', 'Allow forwarding of future guard checks to Grafana Cloud'],
    ['promptChange', 'Apply changes to prompt checks that Replay did not test'],
  ];
  const required = checks.filter(([key]) => review?.[key]);
  return (
    <>
      {required.length > 0 && (
        <fieldset className="gr-pills gr-stack" disabled={saving}>
          <legend>Confirm each change to apply</legend>
          {required.map(([key, label]) => (
            <label key={key} className="gr-confirm" style={{ display: 'flex', gap: 8 }}>
              <input
                type="checkbox"
                required
                checked={confirmations[key]}
                onChange={(event) => setConfirmations({ ...confirmations, [key]: event.target.checked })}
              />
              {label}
            </label>
          ))}
        </fieldset>
      )}
      <Stack direction="row" justify="flex-end" wrap="wrap" gap={8}>
        <button type="button" className="gr-action" disabled={saving} onClick={onClose}>
          Cancel
        </button>
        <button
          type="button"
          className="gr-action gr-primary gr-call-action"
          disabled={saving || !review || required.some(([key]) => !confirmations[key])}
          onClick={() => onApply(confirmations)}
        >
          <Icon name="shield" size={14} /> {saving ? 'Applying…' : 'Apply and enforce'}
        </button>
      </Stack>
    </>
  );
}

export function ReplayReviewDialog({
  baseline,
  draft,
  scope,
  run,
  stale,
  reason,
  saving,
  onClose,
  onApply,
}: ReplayReviewDialogProps) {
  const evaluable = run && run.coverage.calls > run.stats.proposed.unknown;
  const review = !stale && !reason && evaluable ? run.review : undefined;
  const proposal = review ?? draft;
  const enableMaster = !baseline.enabled && proposal.enabled;
  const packChanges = Object.keys(proposal.edits).length > 0;
  const scopeChanged = !run || !sameScope(scope, run.scope);
  return (
    <ReplayDialog
      title="Apply proposed guards?"
      desc="Replay filters do not limit future enforcement. These rules apply to all checks that reach this local daemon."
      onClose={() => {
        if (!saving) onClose();
      }}
    >
      {reason && (
        <div role="alert">
          <Notice kind="warning" title={stale && run ? 'These results are out of date' : 'Cannot apply this draft'}>
            {reason}
          </Notice>
        </div>
      )}
      <ReviewChanges baseline={baseline} draft={proposal} />
      {scopeChanged && <div>Draft scope: {reviewScope(scope, baseline.coverage)}</div>}
      {run && <ReviewImpact run={run} stale={stale} />}
      <Stack gap={8}>
        {packChanges && (
          <div>
            Pack changes take effect on the next check. Saving rewrites <code>guards.toml</code> and removes TOML
            comments and formatting.
          </div>
        )}
        {enableMaster && <div>Restart your coding agents after enabling guards.</div>}
        {(review?.forwarding || review?.newForwarding) && (
          <Notice kind="warning" title={review.newForwarding ? 'Cloud forwarding starts' : 'Cloud forwarding stays on'}>
            Unless local guards block the request, Grafana Cloud receives the tool call or outgoing conversation after
            local redactions. This includes sessions with metadata-only capture.
          </Notice>
        )}
        <div className="gr-caption">Cloud rules aren’t replayed. They can still affect live calls.</div>
      </Stack>
      <ReviewActions key={review?.fingerprint} review={review} saving={saving} onClose={onClose} onApply={onApply} />
    </ReplayDialog>
  );
}

function DecisionCard({
  label,
  decision,
  baseline,
}: {
  label: string;
  decision: ReplayDecision;
  baseline: ReplayBaseline;
}) {
  const rules = new Set([decision.rule, ...(decision.transforms ?? [])]);
  const names = Array.from(rules, (id) => (id && replayPack(baseline, id)?.title) || id).filter(Boolean);
  return (
    <SurfaceCard className="gr-decision">
      <div>{label}</div>
      <ReplayBadge outcome={decision.outcome} />
      <div>{names.join(' · ') || (decision.outcome === 'allowed' ? 'No local block or redaction.' : 'Local rule')}</div>
    </SurfaceCard>
  );
}

const feedbackOptions = [
  { value: 'expected', label: 'Expected' },
  { value: 'unwanted', label: 'Would interrupt work' },
  { value: 'unsure', label: 'Not sure' },
];

export interface ReplayActions {
  active: boolean;
  baseline: ReplayBaseline;
  stale: boolean;
  onExclude: (pack: string, command: string) => void;
  onOpenConversation?: (target: OpenTarget) => void;
}

interface ReplayCallDrawerProps extends ReplayActions {
  selected: ReplayRow;
  detail?: ReplayDetail;
  failed: boolean;
  onRetry: () => void;
  onClose: () => void;
  feedback?: string;
  onFeedback: (value: string) => void;
}

export function ReplayCallDrawer({
  active,
  selected,
  detail,
  failed,
  onRetry,
  onClose,
  feedback,
  onFeedback,
  baseline,
  stale,
  onExclude,
  onOpenConversation,
}: ReplayCallDrawerProps) {
  useLayoutEffect(() => {
    if (!active) onClose();
  }, [active, onClose]);
  const row = detail?.row ?? selected;
  const { pack, command, title } = replayMatch(baseline, row);
  const target = row.conversation && {
    id: row.conversation,
    generation_id: row.generation,
    ordinal: row.generation ? row.ordinal : undefined,
    record_version: row.record_version,
  };
  const redacted = row.current.outcome === 'redacted' || row.proposed.outcome === 'redacted';
  return (
    <ReplayDialog
      drawer
      title={command ? `${title}: ${command.label}` : title}
      desc={[row.agent, row.project, row.title, callTime(row.at)].filter(Boolean).join(' · ')}
      onClose={onClose}
    >
      {failed ? (
        <div role="alert">
          <Notice kind="error" title="Could not load this call.">
            <button type="button" className="gr-link" onClick={onRetry}>
              Try again
            </button>
          </Notice>
        </div>
      ) : !detail ? (
        <div role="status">Loading call details…</div>
      ) : (
        <>
          {stale && <Notice kind="warning" title="These decisions are from the last replay." />}
          <div className="gr-decisions">
            <DecisionCard
              label={baseline.enabled ? 'Active configuration' : 'Guards off'}
              decision={row.current}
              baseline={baseline}
            />
            <DecisionCard label="Proposed configuration" decision={row.proposed} baseline={baseline} />
          </div>
          <section>
            <h3>What the agent attempted</h3>
            {row.attempt?.length ? (
              <pre>
                <code>
                  {row.attempt.map((part) => (part.match ? <mark key={part.text}>{part.text}</mark> : part.text))}
                </code>
              </pre>
            ) : (
              <div>No safe input preview is available.</div>
            )}
            <div className="gr-caption">
              {row.tool} tool{row.generation && ` · Call ${formatInteger(row.ordinal + 1)} in this generation`}
            </div>
            {redacted && <div className="gr-caption">Guard Replay masks known secrets regardless of the decision.</div>}
          </section>
          <section>
            <h3>Why it matched</h3>
            <div>{row.explanation}</div>
            <div className="gr-caption">
              {countLabel(detail.frequency.calls, 'call')} in {countLabel(detail.frequency.sessions, 'session')}{' '}
              {command ? 'matched this command in the replay.' : 'changed decision under this rule.'}
            </div>
          </section>
          <section>
            <h3>What the local decision means</h3>
            <div>
              {row.proposed.outcome === 'blocked'
                ? 'The proposed guards would ask the host to block this call.'
                : row.proposed.outcome === 'redacted'
                  ? 'The proposed guards would return rewritten input. The host may not use that input.'
                  : 'The proposed local guards would let this call through without a rewrite.'}
            </div>
            <div className="gr-caption">
              Replay cannot tell which checks the host ran in this session or what the agent would do next.
            </div>
          </section>
          <fieldset className="gr-pills">
            <legend>Was this the right decision for this call?</legend>
            <PillToggle options={feedbackOptions} value={feedback} onChange={onFeedback} />
            <div className="gr-caption">Your answer stays with this experiment.</div>
          </fieldset>
          <div className="gr-call-actions">
            {target ? (
              <a
                className="gr-action gr-call-action"
                href={conversationPath(target.id, target.generation_id, target.ordinal, target.record_version)}
                onClick={(event) => {
                  if (!onOpenConversation || !isPlainLeftClick(event)) return;
                  event.preventDefault();
                  onClose();
                  onOpenConversation(target);
                }}
              >
                <Icon name="extlink" size={14} /> Open conversation
              </a>
            ) : (
              <div className="gr-caption">No conversation link is available.</div>
            )}
            {!stale && pack && command && row.proposed.outcome === 'blocked' && (
              <>
                <button
                  className="gr-action gr-call-action"
                  type="button"
                  onClick={() => {
                    onClose();
                    onExclude(pack.id, command.id);
                  }}
                >
                  <Icon name="check" size={14} /> Allow {command.label} in proposed config
                </button>
                <div className="gr-caption">Only {pack.title} changes. Other guards may still block this call.</div>
              </>
            )}
          </div>
        </>
      )}
    </ReplayDialog>
  );
}
