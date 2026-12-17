import { useEffect, useRef, useState } from 'react';
import { formatInteger } from './formatters';
import {
  callTime,
  countLabel,
  outcomeLabels,
  type ReplayActions,
  ReplayBadge,
  ReplayCallDrawer,
  replayMatch,
  replayPack,
} from './guard-replay-dialogs';
import { ReplayError, replayRequest } from './guard-replay-state';
import { Notice, PillToggle, SurfaceCard } from './notices';
import { AgentPill, Badge, Icon } from './shell';
import type {
  ReplayBaseline,
  ReplayDetail,
  ReplayOutcome,
  ReplayPage,
  ReplayRow,
  ReplayRun,
  ReplayStats,
} from './types';

interface ReplayResultsProps extends ReplayActions {
  run: ReplayRun;
  previous: ReplayRun | null;
  previousNumber?: number;
  onExpired: () => void;
}

const outcomes: ReplayOutcome[] = ['allowed', 'blocked', 'redacted', 'unknown'];

function Comparison({ run, previous, previousNumber, baseline }: ReplayResultsProps) {
  const { stats, coverage } = run;
  const { changed, current, proposed } = stats;
  const unevaluable = proposed.unknown === coverage.calls;
  const priorLabel = previousNumber ? `Replay ${previousNumber}` : 'Previous replay';
  const difference = previous ? changed.calls - previous.stats.changed.calls : 0;
  const headline = unevaluable
    ? 'Could not evaluate any recorded calls'
    : changed.calls
      ? `${countLabel(changed.calls, 'call')} would get a different decision`
      : 'No decisions would change';
  return (
    <div className="gr-stack">
      <div>
        <div className="gr-headline" role="status">
          <h2>{headline}</h2>
          {difference !== 0 && (
            <Badge tone="neutral">
              {formatInteger(Math.abs(difference))} {difference > 0 ? 'more' : 'fewer'} than{' '}
              {previousNumber ? priorLabel : 'the previous replay'}
            </Badge>
          )}
        </div>
        {changed.calls > 0 && (
          <span>
            In {formatInteger(changed.sessions)} of {countLabel(coverage.sessions, 'session')} over the last{' '}
            {run.scope.days} days.{' '}
          </span>
        )}
        {baseline.enabled ? 'Current uses your active local guards.' : 'Current: Guards off.'} Proposed uses the draft
        from this replay.
      </div>
      <div className="gr-tiles">
        {outcomes.map((key) => {
          const delta = proposed[key] - current[key];
          const prior = previous?.stats.proposed[key];
          return (
            <SurfaceCard key={key} className="gr-tile">
              <div>
                {outcomeLabels[key]}
                {key !== 'unknown' && ' calls'}
              </div>
              <div className="gr-values">
                <span>
                  <span className="sr-only">Current: </span>
                  {formatInteger(current[key])}
                </span>
                <span aria-hidden="true">→</span>
                <strong>
                  <span className="sr-only">Proposed: </span>
                  {formatInteger(proposed[key])}
                </strong>
              </div>
              <div className="gr-delta">
                {delta ? `${delta > 0 ? '+' : '−'}${countLabel(Math.abs(delta), 'call')}` : 'No change'}
              </div>
              {prior !== undefined && prior !== proposed[key] && (
                <div>
                  {priorLabel}: {formatInteger(prior)}
                </div>
              )}
            </SurfaceCard>
          );
        })}
      </div>
      {proposed.unknown > 0 && (
        <details className="gr-gaps">
          <summary>Why couldn’t Replay evaluate {countLabel(proposed.unknown, 'call')}?</summary>
          Some agents never stored the original tool inputs. Replay needs complete inputs and rule context for both
          configurations.
          <ul>
            {Object.entries(stats.gaps).map(([reason, count]) => (
              <li key={reason}>
                {reason}: {formatInteger(count)}
              </li>
            ))}
          </ul>
        </details>
      )}
      {!unevaluable && (
        <div className="gr-caption">
          {changed.calls
            ? 'More blocks are not better on their own. Check whether a block would interrupt routine work before you decide.'
            : 'Both configurations made the same decisions on the calls Replay could evaluate. Future calls can differ.'}
        </div>
      )}
    </div>
  );
}

function changeFilters(stats: ReplayStats) {
  const options = [{ value: '', label: `All changes · ${formatInteger(stats.changed.calls)}` }];
  for (const value of ['blocked', 'redacted', 'allowed']) {
    const count = outcomes.reduce((sum, from) => sum + (stats.transitions[`${from}:${value}`] ?? 0), 0);
    if (count || value !== 'allowed') options.push({ value, label: `Newly ${value} · ${formatInteger(count)}` });
  }
  return options;
}

function useReplayRead<T>(onExpired: () => void) {
  const pending = useRef<AbortController | null>(null);
  const [status, setStatus] = useState<'ready' | 'loading' | 'failed'>('ready');
  useEffect(() => () => pending.current?.abort(), []);
  const cancel = () => {
    pending.current?.abort();
    setStatus('ready');
  };
  const load = (body: object, done: (data: T) => void, delay = 0) => {
    pending.current?.abort();
    const controller = new AbortController();
    pending.current = controller;
    const { signal } = controller;
    setStatus('loading');
    const send = () => {
      replayRequest<T>(body, signal).then(
        (data) => {
          if (signal.aborted) return;
          setStatus('ready');
          done(data);
        },
        (error) => {
          if (signal.aborted) return;
          setStatus('failed');
          if (error instanceof ReplayError && error.status === 410) onExpired();
        },
      );
    };
    if (!delay) return send();
    const timer = window.setTimeout(send, delay);
    signal.addEventListener('abort', () => window.clearTimeout(timer), { once: true });
  };
  return { status, load, cancel };
}

function focusPageStart(button: HTMLButtonElement | null) {
  button?.focus();
}

interface ChangedCallsProps extends ReplayActions {
  run: ReplayRun;
  onExpired: () => void;
  answers: Record<string, string>;
  onFeedback: (key: string, value: string) => void;
}

function ChangedCalls({ run, onExpired, answers, onFeedback, ...actions }: ChangedCallsProps) {
  const [search, setSearch] = useState('');
  const [filter, setFilter] = useState('');
  const [page, setPage] = useState<ReplayPage | null>(run.page);
  const more = useRef<HTMLButtonElement>(null);
  const [pageStart, setPageStart] = useState<string>();
  const [selected, setSelected] = useState<ReplayRow>();
  const [detail, setDetail] = useState<ReplayDetail>();
  const [expired, setExpired] = useState(false);
  const expire = () => {
    setExpired(true);
    setSelected(undefined);
    onExpired();
  };
  const pages = useReplayRead<ReplayPage>(expire);
  const details = useReplayRead<ReplayDetail>(expire);
  const inspect = (row: ReplayRow) => {
    setSelected(row);
    setDetail(undefined);
    details.load({ op: 'detail', runId: run.runId, key: row.key }, setDetail);
  };
  const query = (text: string, change: string, cursor?: string) => {
    setSearch(text);
    setFilter(change);
    setPageStart(undefined);
    if (!cursor && !text && !change) {
      pages.cancel();
      setPage(run.page);
      return;
    }
    if (!cursor) setPage(null);
    pages.load(
      { op: 'page', runId: run.runId, search: text, filter: change, cursor },
      (next) => {
        if (cursor && document.activeElement === more.current) setPageStart(next.rows[0]?.key);
        setPage(cursor && page ? { ...next, rows: [...page.rows, ...next.rows] } : next);
      },
      search !== text ? 160 : 0,
    );
  };
  const answerKey = selected && `${run.inputs}:${selected.key}:${selected.proposed.outcome}`;
  return (
    <SurfaceCard className="gr-stack gr-result-card">
      <div className="gr-split">
        <h3>Calls with a different decision</h3>
        <input
          type="search"
          className="gr-call-search"
          aria-label="Search affected calls"
          placeholder="Search commands, sessions or projects"
          autoComplete="off"
          spellCheck={false}
          value={search}
          maxLength={256}
          disabled={expired}
          onChange={(event) => query(event.currentTarget.value, filter)}
        />
      </div>
      <fieldset className="gr-pills" aria-label="Filter by change">
        <PillToggle
          options={changeFilters(run.stats)}
          value={filter}
          onChange={(value) => query(search, value)}
          disabled={expired}
        />
      </fieldset>
      {page && page.rows.length > 0 && (
        // biome-ignore lint/a11y/noNoninteractiveTabindex: Keyboard users need to scroll across the table on narrow screens.
        <section className="gr-call-scroll" aria-label="Affected calls" tabIndex={0}>
          <table aria-label="Calls with a different decision" className="gr-call-table">
            <thead>
              <tr>
                <th scope="col">Attempted tool call</th>
                <th scope="col">Agent, project and session</th>
                <th scope="col">Matched guard</th>
                <th scope="col">Current → proposed</th>
                <th scope="col">
                  <span className="sr-only">Details</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {page.rows.map((row) => {
                const { command, title } = replayMatch(actions.baseline, row);
                const preview = row.attempt?.map((part) => part.text).join('') || 'No safe preview';
                return (
                  <tr key={row.key} className={selected?.key === row.key ? 'gr-selected' : undefined}>
                    <td>
                      <code title={preview}>{preview}</code>
                      <small>{row.tool}</small>
                    </td>
                    <td>
                      <div>
                        <AgentPill name={row.agent} size="sm" /> {row.project}
                      </div>
                      <small title={row.title}>
                        {row.title || 'Untitled session'} · {callTime(row.at)}
                      </small>
                    </td>
                    <td>
                      <div>{title}</div>
                      {command && <small>{command.label}</small>}
                    </td>
                    <td>
                      <div className="gr-outcomes">
                        <ReplayBadge outcome={row.current.outcome} /> → <ReplayBadge outcome={row.proposed.outcome} />
                      </div>
                    </td>
                    <td>
                      <button
                        className="gr-icon-btn"
                        type="button"
                        ref={row.key === pageStart ? focusPageStart : undefined}
                        aria-haspopup="dialog"
                        aria-label={`Inspect call: ${row.tool} · ${preview} · ${row.title || callTime(row.at)}`}
                        disabled={expired}
                        onClick={(event) => {
                          event.currentTarget.focus({ preventScroll: true });
                          inspect(row);
                        }}
                      >
                        <Icon name="cright" />
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </section>
      )}
      {!expired && (
        <div className="gr-split gr-caption">
          {pages.status === 'failed' ? (
            <div role="alert">
              Could not load the affected calls.{' '}
              <button type="button" className="gr-link" onClick={() => query(search, filter, page?.cursor)}>
                Try again
              </button>
            </div>
          ) : (
            <span role="status">
              {pages.status === 'loading'
                ? 'Loading calls…'
                : page?.total
                  ? `Showing ${formatInteger(page.rows.length)} of ${formatInteger(page.total)}, newest first`
                  : 'No calls match this search and filter.'}
            </span>
          )}
          {page?.cursor && pages.status !== 'failed' && (
            <button
              type="button"
              ref={more}
              className="gr-link"
              aria-disabled={pages.status === 'loading'}
              onClick={() => {
                if (pages.status === 'ready') query(search, filter, page.cursor);
              }}
            >
              Show {formatInteger(Math.min(run.page.rows.length, page.total - page.rows.length))} more
            </button>
          )}
        </div>
      )}
      {selected && answerKey && (
        <ReplayCallDrawer
          {...actions}
          selected={selected}
          detail={detail}
          failed={details.status === 'failed'}
          onRetry={() => inspect(selected)}
          onClose={() => {
            details.cancel();
            setSelected(undefined);
          }}
          feedback={answers[answerKey]}
          onFeedback={(value) => onFeedback(answerKey, value)}
        />
      )}
    </SurfaceCard>
  );
}

function GuardBreakdown({ run, baseline }: { run: ReplayRun; baseline: ReplayBaseline }) {
  const guards = Object.entries(run.stats.guards).sort(([, a], [, b]) => b.calls - a.calls);
  return (
    <SurfaceCard className="gr-stack gr-result-card">
      <div className="gr-split">
        <h3>Where the changes come from</h3>
        <div className="gr-caption">Share of calls with a different decision</div>
      </div>
      {!!(run.stats.transitions['blocked:allowed'] || run.stats.transitions['redacted:allowed']) && (
        <div className="gr-caption">Newly allowed calls count under the guard that blocked or redacted them.</div>
      )}
      {guards.map(([id, frequency]) => {
        const pack = replayPack(baseline, id);
        const proposed = pack && (run.review.edits[pack.id] ?? pack);
        const matches =
          pack &&
          baseline.commands[pack.id]?.flatMap((command) => {
            const count = run.stats.commands[`${pack.id}:${command.id}`]?.calls;
            if (!count) return [];
            const excluded = proposed?.excluded?.includes(command.id);
            const status = !proposed?.enabled ? ' (pack off)' : excluded ? ' (excluded)' : '';
            return [`${command.label} ${formatInteger(count)}${status}`];
          });
        return (
          <div className="gr-guard" key={id}>
            <div className="gr-split">
              <div>
                {pack?.title || id || 'Custom rule'}{' '}
                {pack &&
                  (pack.kind === 'redact' ? <Badge tone="purple">Redact</Badge> : <Badge tone="error">Block</Badge>)}
              </div>
              <span>
                {countLabel(frequency.calls, 'call')} in {countLabel(frequency.sessions, 'session')}
              </span>
            </div>
            <div className="gr-track" aria-hidden="true">
              <div style={{ width: `${(frequency.calls / run.stats.changed.calls) * 100}%` }} />
            </div>
            {matches && matches.length > 0 && (
              <div className="gr-caption">Command matches across all calls (can overlap): {matches.join(' · ')}</div>
            )}
          </div>
        );
      })}
    </SurfaceCard>
  );
}

export function ReplayResults(props: ReplayResultsProps) {
  const [answers, setAnswers] = useState<Record<string, string>>({});
  const { run, baseline } = props;
  if (!run.coverage.calls) {
    return <Notice title="No recorded tool calls">Try a different time range or clear the filters.</Notice>;
  }
  return (
    <div className="gr-stack gr-results">
      <Comparison {...props} />
      {run.stats.changed.calls > 0 && (
        <>
          <ChangedCalls
            key={run.runId}
            {...props}
            answers={answers}
            onFeedback={(key, value) => setAnswers((current) => ({ ...current, [key]: value }))}
          />
          <GuardBreakdown run={run} baseline={baseline} />
        </>
      )}
    </div>
  );
}
