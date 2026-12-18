import type { CSSProperties, ReactNode } from 'react';
import { Fragment, useEffect, useId, useMemo, useRef, useState } from 'react';
import { formatEstimate } from './detail';
import {
  type CostEstimate,
  ESTIMATED_COST_TOOLTIP,
  formatCostEstimate,
  formatDuration,
  formatTokens,
  NO_VALUE,
} from './formatters';
import { type ConversationView, conversationViewPath, isPlainLeftClick } from './routing';
import { AgentPill, Badge, Icon, ModelPill } from './shell';
import {
  type BreakdownTone,
  clock,
  defaultSelection,
  estimateLabelPx,
  type Focus,
  findingSelection,
  focusRuns,
  markerLit,
  type ProfileRun,
  placeLabel,
  ROLE_LABEL,
  type RunRole,
  runAriaLabel,
  runMarkers,
  runTip,
  runVerdict,
  type SubagentProfile,
  TREE_INDENT,
  timelineTicks,
  tokenBreakdown,
  treeGuides,
} from './subagent-profile';

// ============================================================
// Subagent profiler: the Subagents view of a session
// ============================================================

const ROLE_LOOK: Record<RunRole, { solid: string; line: string }> = {
  main: { solid: 'var(--role-main)', line: 'var(--role-main-line)' },
  explore: { solid: 'var(--viz-blue)', line: 'var(--role-explore-line)' },
  work: { solid: 'var(--viz-green)', line: 'var(--role-work-line)' },
  pass: { solid: 'var(--viz-orange)', line: 'var(--role-pass-line)' },
};

const TONE_COLOR: Record<Exclude<BreakdownTone, 'output'>, string> = {
  context: 'var(--tool-neutral)',
  repeat: 'var(--warning-main)',
  edit: 'var(--error-text)',
  tool: 'var(--fg3)',
};

const MIN_GUTTER = 52;
// The track's width before it is measured, and in tests.
const DEFAULT_TRACK_PX = 1000;
const STRIP_H = 24;
const MONO = 'var(--fontFamilyMonospace)';

const pct = (fraction: number) => `${(fraction * 100).toFixed(3)}%`;
const estimateText = (estimate: CostEstimate) => (estimate.value == null ? NO_VALUE : formatCostEstimate(estimate));
const quoted = (run: ProfileRun) => `“${run.name}”`;
const basename = (path: string) => path.split('/').filter(Boolean).pop() || path;

const WORDS = ['zero', 'one', 'two', 'three', 'four', 'five', 'six', 'seven', 'eight', 'nine', 'ten'];
const ORDINALS = [
  'zeroth',
  'first',
  'second',
  'third',
  'fourth',
  'fifth',
  'sixth',
  'seventh',
  'eighth',
  'ninth',
  'tenth',
];
const numberWord = (n: number) => WORDS[n] ?? String(n);
const ordinal = (n: number) => ORDINALS[n] ?? `${n}th`;
const capitalize = (text: string) => text.charAt(0).toUpperCase() + text.slice(1);
const plural = (n: number, one: string, many: string) => `${n} ${n === 1 ? one : many}`;

const panelStyle: CSSProperties = {
  display: 'flex',
  flexDirection: 'column',
  padding: '16px 18px',
  background: 'var(--bg-primary)',
  border: '1px solid var(--border-weak)',
  borderRadius: 2,
};

const sectionTitleStyle: CSSProperties = {
  margin: 0,
  fontFamily: MONO,
  fontSize: 10,
  lineHeight: '16px',
  fontWeight: 400,
  letterSpacing: '0.1em',
  color: 'var(--fg3)',
};

const asideStyle: CSSProperties = {
  marginLeft: 'auto',
  fontFamily: MONO,
  fontSize: 10.5,
  lineHeight: '16px',
  color: 'var(--fg3)',
};

const codeStyle: CSSProperties = { fontFamily: MONO, fontSize: 11.5, color: 'var(--fg1)' };

let measureContext: CanvasRenderingContext2D | null | undefined;

// Measures with the page's fonts where a canvas is available and falls back
// to the design's per-character estimate.
function labelWidth(name: string, wall: string): number {
  if (measureContext === undefined) {
    try {
      measureContext = document.createElement('canvas').getContext('2d');
    } catch (_) {
      measureContext = null;
    }
  }
  if (!measureContext) return estimateLabelPx(name, wall);
  measureContext.font = '500 12px Inter, Helvetica, Arial, sans-serif';
  const nameWidth = measureContext.measureText(name).width;
  measureContext.font = "11px 'Roboto Mono', ui-monospace, SFMono-Regular, Menlo, monospace";
  // 7px gap and 7px padding on each side.
  return nameWidth + measureContext.measureText(wall).width + 21;
}

function useWidth(fallback: number) {
  const ref = useRef<HTMLSpanElement>(null);
  const [width, setWidth] = useState(fallback);
  useEffect(() => {
    const node = ref.current;
    if (!node || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => setWidth(node.clientWidth || fallback));
    observer.observe(node);
    return () => observer.disconnect();
  }, [fallback]);
  return [ref, width] as const;
}

interface StatProps {
  value: string;
  label: string;
  color?: string;
  title?: string;
}

function Stat({ value, label, color = 'var(--fg-max)', title }: StatProps) {
  return (
    <div>
      <div title={title} style={{ fontFamily: MONO, fontSize: 18, lineHeight: '24px', color }}>
        {value}
      </div>
      <div style={{ marginTop: 2, fontSize: 11, lineHeight: '16px', color: 'var(--fg3)' }}>{label}</div>
    </div>
  );
}

function SessionStats({ profile }: { profile: SubagentProfile }) {
  const id = useId();
  const subagents = profile.runs.length - 1;
  const avoidable = profile.avoidable;
  return (
    <section aria-labelledby={id} style={{ ...panelStyle, gap: 10 }}>
      <h2 id={id} style={sectionTitleStyle}>
        SESSION
      </h2>
      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(150px, 1fr))', gap: '12px 24px' }}>
        <Stat value={formatDuration(profile.span)} label="elapsed" />
        <Stat value={String(profile.runs.length)} label={`agents · ${plural(subagents, 'subagent', 'subagents')}`} />
        <Stat
          value={String(profile.depth)}
          label={profile.depth === 1 ? 'level of delegation' : 'levels of delegation'}
        />
        <Stat value={String(profile.peak.alive)} label={`running at once · ${profile.peak.working} working`} />
        <Stat value={formatTokens(profile.tokens)} label="tokens" />
        <Stat value={formatEstimate(profile.cost)} label="estimated cost" title={ESTIMATED_COST_TOOLTIP} />
        <Stat
          value={estimateText(avoidable.cost)}
          label={`avoidable · ${formatTokens(avoidable.tokens)} tokens`}
          color={avoidable.tokens > 0 ? 'var(--warning-text)' : 'var(--fg-max)'}
          title={ESTIMATED_COST_TOOLTIP}
        />
      </div>
    </section>
  );
}

interface FindingCardProps {
  tone: 'warning' | 'error';
  title: string;
  badge: string;
  pressed: boolean;
  onToggle: () => void;
  figures: string[];
  children: ReactNode;
}

function FindingCard({ tone, title, badge, pressed, onToggle, figures, children }: FindingCardProps) {
  return (
    <button
      type="button"
      className="subagent-finding"
      aria-pressed={pressed}
      onClick={onToggle}
      style={{
        display: 'flex',
        flexDirection: 'column',
        alignItems: 'stretch',
        gap: 8,
        margin: 0,
        padding: '12px 14px',
        border: `1px solid ${pressed ? `var(--${tone}-border)` : 'var(--border-medium)'}`,
        borderRadius: 2,
        background: pressed ? `var(--${tone}-hover)` : 'transparent',
        color: 'var(--fg1)',
        fontFamily: 'var(--fontFamily)',
        textAlign: 'left',
        cursor: 'pointer',
      }}
    >
      <span style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
        <span
          style={{
            width: 6,
            height: 6,
            flexShrink: 0,
            borderRadius: '50%',
            background: tone === 'error' ? 'var(--error-main)' : 'var(--warning-main)',
          }}
        />
        <span style={{ fontSize: 13, lineHeight: '20px', fontWeight: 500, color: 'var(--fg-max)' }}>{title}</span>
        <span style={{ marginLeft: 'auto' }}>
          <Badge tone={tone}>{badge}</Badge>
        </span>
      </span>
      {children}
      <span
        style={{
          display: 'flex',
          flexWrap: 'wrap',
          gap: '4px 14px',
          fontFamily: MONO,
          fontSize: 11.5,
          lineHeight: '18px',
          color: 'var(--fg1)',
        }}
      >
        {figures.map((figure) => (
          <span key={figure}>{figure}</span>
        ))}
      </span>
      <span
        className="subagent-finding-cta"
        style={{
          marginTop: 'auto',
          paddingTop: 2,
          display: 'inline-flex',
          alignItems: 'center',
          gap: 4,
          fontSize: 12,
          lineHeight: '18px',
          color: 'var(--fg-link)',
        }}
      >
        {pressed ? 'Clear highlight' : 'Highlight in the timeline'}
        <Icon name="cright" size={12} />
      </span>
    </button>
  );
}

function Body({ children }: { children: ReactNode }) {
  return <span style={{ fontSize: 12.5, lineHeight: '19px', color: 'var(--fg2)' }}>{children}</span>;
}

interface FindingsProps {
  profile: SubagentProfile;
  focus: Focus;
  onToggle: (focus: Focus) => void;
}

function Findings({ profile, focus, onToggle }: FindingsProps) {
  const id = useId();
  const top = profile.delegation[0];
  const reads = profile.reads;
  const pair = profile.edits?.pairs[0];
  const count = [top, reads, pair].filter(Boolean).length;
  const cards: ReactNode[] = [];
  if (top) {
    const chain = [...top.passes, top.worker];
    const kinds = new Set(top.passes.map((run) => run.agent.split('/').pop() || ''));
    const only = kinds.size === 1 ? [...kinds][0] : '';
    // Claude Code names a subagent of no type "subagent", which reads as "subagent agents".
    const kind = only && only !== 'subagent' ? `${only} ` : '';
    const reread = top.passes.some((run) => run.calls.some((call) => reads?.redundant.includes(call)));
    const workerEdited = top.worker.calls.some((call) => call.kind === 'edit');
    const others = profile.delegation.slice(1).reduce((sum, chain) => sum + chain.passes.length, 0);
    const n = top.passes.length;
    cards.push(
      <FindingCard
        key="cascade"
        tone="warning"
        title={n >= 2 ? `A ${numberWord(chain.length)}-level delegation cascade` : 'An agent passed its assignment on'}
        badge="pass-through"
        pressed={focus === 'cascade'}
        onToggle={() => onToggle('cascade')}
        figures={[
          `${formatTokens(top.tokens)} tokens`,
          estimateText(top.cost),
          `${formatDuration(top.delay)} before work began`,
        ]}
      >
        <span
          style={{
            display: 'flex',
            flexWrap: 'wrap',
            alignItems: 'center',
            gap: '4px 6px',
            fontFamily: MONO,
            fontSize: 11.5,
            lineHeight: '18px',
            color: 'var(--fg1)',
          }}
        >
          {chain.map((run, index) => (
            <Fragment key={run.id}>
              {index > 0 && (
                <>
                  <Icon name="cright" size={12} style={{ color: 'var(--fg3)' }} />
                  <span className="sr-only">handed to</span>
                </>
              )}
              <span>{run.name}</span>
            </Fragment>
          ))}
        </span>
        <Body>
          {capitalize(numberWord(n))} {kind}
          {n === 1 ? 'agent' : 'agents'} loaded context{reread ? ' and re-read the same files' : ''}, then passed the
          assignment on almost word for word.{' '}
          {n >= 2
            ? `Only the ${ordinal(chain.length)} ${workerEdited ? 'changed any code' : 'did the work'}.`
            : `The agent it started ${workerEdited ? 'changed the code' : 'did the work'}.`}
          {others > 0 &&
            ` ${plural(others, 'other agent', 'other agents')} also passed ${others === 1 ? 'its' : 'their'} assignment on.`}
        </Body>
      </FindingCard>,
    );
  }
  if (reads) {
    const [first, second, ...rest] = reads.files;
    cards.push(
      <FindingCard
        key="reads"
        tone="warning"
        title={`One file, read by ${numberWord(first?.runs ?? 0)} agents`}
        badge="identical reads"
        pressed={focus === 'reads'}
        onToggle={() => onToggle('reads')}
        figures={
          reads.tokens > 0
            ? [`${formatTokens(reads.tokens)} tokens repeated`, estimateText(reads.cost), `${reads.agents} agents`]
            : ['result sizes not recorded', `${reads.agents} agents`]
        }
      >
        <Body>
          {first && <span style={codeStyle}>{first.path}</span>} was read {first?.reads} times
          {second && (
            <>
              {' '}
              and <span style={codeStyle}>{second.path}</span> {second.reads} times
            </>
          )}
          , all at the same revision.
          {rest.length > 0 && ` ${plural(rest.length, 'other file was', 'other files were')} also read more than once.`}{' '}
          Every agent paid for its own copy.
        </Body>
      </FindingCard>,
    );
  }
  if (pair && profile.edits) {
    const editors = new Set(
      profile.edits.pairs
        .filter((item) => item.path === pair.path)
        .flatMap((item) => [item.first.run, item.second.run]),
    );
    const gap = formatDuration(pair.second.call.at - pair.first.call.at);
    const more = profile.edits.pairs.length - 1;
    cards.push(
      <FindingCard
        key="edits"
        tone="error"
        title={`${capitalize(numberWord(editors.size))} agents edited ${basename(pair.path)} at once`}
        badge="same-file edit"
        pressed={focus === 'edits'}
        onToggle={() => onToggle('edits')}
        figures={[`edits at ${clock(pair.first.call.at)} and ${clock(pair.second.call.at)}`, `${gap} apart`]}
      >
        <Body>
          {quoted(pair.first.run)} and {quoted(pair.second.run)} ran in parallel and both edited{' '}
          <span style={codeStyle}>{pair.path}</span>. The second edit came {gap} later
          {pair.stale ? ', from a copy read before the first, so it may have overwritten the first edit.' : '.'}
          {more > 0 && ` ${plural(more, 'more pair', 'more pairs')} of agents edited a file at once.`}
        </Body>
      </FindingCard>,
    );
  }
  return (
    <section aria-labelledby={id} style={{ display: 'flex', flexDirection: 'column', gap: 10 }}>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12 }}>
        <h2 id={id} style={sectionTitleStyle}>
          WORTH A LOOK
        </h2>
        {count > 0 && <span style={asideStyle}>{plural(count, 'finding', 'findings')} · pick one to highlight it</span>}
      </div>
      {count === 0 ? (
        <p style={{ margin: 0, fontSize: 12.5, lineHeight: '19px', color: 'var(--fg2)' }}>
          Nothing stood out. No agent passed its assignment on almost unchanged, no two agents read identical content,
          and no two agents edited the same file at once.
        </p>
      ) : (
        <div
          style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(min(360px, 100%), 1fr))', gap: 12 }}
        >
          {cards}
        </div>
      )}
    </section>
  );
}

function LegendSwatch({ color, children }: { color: string; children: ReactNode }) {
  return (
    <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
      <span style={{ width: 12, height: 8, borderRadius: 2, background: color }} />
      {children}
    </span>
  );
}

function Legend() {
  return (
    <div
      style={{
        display: 'flex',
        flexWrap: 'wrap',
        alignItems: 'center',
        gap: '6px 16px',
        fontSize: 11.5,
        lineHeight: '16px',
        color: 'var(--fg2)',
      }}
    >
      {(['main', 'explore', 'work', 'pass'] as const).map((role) => (
        <LegendSwatch key={role} color={ROLE_LOOK[role].solid}>
          {ROLE_LABEL[role]}
        </LegendSwatch>
      ))}
      <span aria-hidden="true" style={{ width: 1, height: 12, background: 'var(--border-medium)' }} />
      <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
        <span style={{ display: 'flex', alignItems: 'flex-end', width: 24, height: 10 }}>
          <span style={{ width: 5, height: 10, borderRadius: 1, background: 'var(--role-main)' }} />
          <span style={{ flex: 1, height: 2, background: 'var(--role-main-line)' }} />
          <span style={{ width: 3, height: 10, borderRadius: 1, background: 'var(--role-main)' }} />
        </span>
        waiting on a subagent
      </span>
      <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
        <span style={{ width: 8, height: 8, borderRadius: '50%', background: 'var(--warning-main)' }} />
        identical read
      </span>
      <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
        <span
          style={{ width: 8, height: 8, margin: '0 1px', transform: 'rotate(45deg)', background: 'var(--error-text)' }}
        />
        same-file edit
      </span>
    </div>
  );
}

interface TimelineRowProps {
  run: ProfileRun;
  profile: SubagentProfile;
  focus: Focus;
  involved: boolean;
  selected: boolean;
  maxOwn: number;
  grid: string;
  trackPx: number;
  onSelect: (id: string) => void;
}

function TimelineRow({ run, profile, focus, involved, selected, maxOwn, grid, trackPx, onSelect }: TimelineRowProps) {
  const look = ROLE_LOOK[run.role];
  const span = profile.span;
  const wall = formatDuration(run.end - run.start);
  const place = placeLabel(run, span, trackPx, labelWidth(run.name, wall));
  const inside = place.width != null;
  const { guides, dot } = treeGuides(run);
  const markers = runMarkers(run, profile);
  const tint = focus === 'edits' ? 'var(--error-hover)' : 'var(--warning-hover)';
  const tip = runTip(run);
  const tokens = formatTokens(run.ownTokens);
  const cost = formatEstimate(run.cost);
  return (
    <button
      type="button"
      className="subagent-row"
      aria-pressed={selected}
      aria-label={runAriaLabel(run)}
      onClick={() => onSelect(run.id)}
      style={{
        display: 'grid',
        gridTemplateColumns: grid,
        columnGap: 16,
        alignItems: 'center',
        width: '100%',
        height: 32,
        margin: 0,
        padding: '0 8px',
        border: 0,
        borderBottom: '1px solid var(--border-weak)',
        background: selected ? 'var(--action-selected)' : focus !== 'none' && involved ? tint : 'transparent',
        opacity: focus === 'none' || involved ? 1 : 0.3,
        color: 'var(--fg1)',
        fontFamily: 'var(--fontFamily)',
        textAlign: 'left',
        cursor: 'pointer',
      }}
    >
      <span aria-hidden="true" style={{ position: 'relative', display: 'block', height: 32 }}>
        {guides.map((line) => (
          <span
            key={`${line.left}:${line.top}:${line.width}`}
            style={{
              position: 'absolute',
              left: line.left,
              top: line.top,
              width: line.width,
              height: line.height,
              background: 'var(--border-strong)',
            }}
          />
        ))}
        <span
          style={{
            position: 'absolute',
            top: 13,
            left: dot,
            width: 6,
            height: 6,
            borderRadius: '50%',
            background: look.solid,
          }}
        />
      </span>
      <span style={{ position: 'relative', display: 'block', height: 32 }}>
        {run.waiting.map(([start, end]) => (
          <span
            key={`wait:${start}`}
            title={tip}
            style={{
              position: 'absolute',
              top: 23,
              height: 2,
              left: pct(start / span),
              width: pct((end - start) / span),
              background: look.line,
            }}
          />
        ))}
        {run.working.map(([start, end]) => (
          <span
            key={`work:${start}`}
            title={tip}
            style={{
              position: 'absolute',
              top: 5,
              height: 20,
              left: pct(start / span),
              width: pct((end - start) / span),
              minWidth: 3,
              borderRadius: 2,
              background: look.solid,
            }}
          />
        ))}
        <span
          style={{
            position: 'absolute',
            top: 5,
            height: 20,
            left: pct(place.at / span),
            width: place.width != null ? pct(place.width / span) : 'auto',
            transform: place.before ? 'translateX(-100%)' : 'none',
            padding: '0 7px',
            overflow: 'hidden',
            textOverflow: 'ellipsis',
            whiteSpace: 'nowrap',
            lineHeight: '20px',
            pointerEvents: 'none',
          }}
        >
          <span
            style={{
              fontSize: 12,
              fontWeight: 500,
              color: inside ? 'var(--bar-label-fg)' : selected ? 'var(--fg-max)' : 'var(--fg1)',
            }}
          >
            {run.name}
          </span>
          <span
            style={{
              marginLeft: 7,
              fontFamily: MONO,
              fontSize: 11,
              color: inside ? 'var(--bar-label-dur)' : 'var(--fg3)',
            }}
          >
            {wall}
          </span>
        </span>
        {markers.map((marker) => {
          const read = marker.kind === 'read';
          return (
            <span
              key={`${marker.kind}:${marker.at}`}
              role="img"
              title={marker.label}
              aria-label={marker.label}
              style={{
                position: 'absolute',
                top: 22,
                left: pct(marker.at / span),
                width: 8,
                height: 8,
                marginLeft: -4,
                borderRadius: read ? '50%' : 1,
                transform: read ? 'none' : 'rotate(45deg)',
                background: read ? 'var(--warning-main)' : 'var(--error-text)',
                boxShadow: '0 0 0 2px var(--bg-primary)',
                opacity: markerLit(marker, run, focus) ? 1 : 0.3,
              }}
            />
          );
        })}
      </span>
      <span style={{ display: 'flex', alignItems: 'center', justifyContent: 'flex-end', gap: 8 }}>
        <span
          style={{
            position: 'relative',
            display: 'block',
            width: 36,
            height: 4,
            background: 'var(--bar-track)',
            borderRadius: 1,
          }}
        >
          <span
            style={{
              position: 'absolute',
              top: 0,
              bottom: 0,
              left: 0,
              width: pct(maxOwn > 0 ? run.ownTokens / maxOwn : 0),
              background: 'var(--fg3)',
              borderRadius: 1,
            }}
          />
        </span>
        <span style={{ fontFamily: MONO, fontSize: 11.5, color: 'var(--fg1)' }}>{tokens}</span>
      </span>
      <span style={{ textAlign: 'right', fontFamily: MONO, fontSize: 11.5, color: 'var(--fg2)' }}>{cost}</span>
    </button>
  );
}

interface TimelineProps {
  profile: SubagentProfile;
  focus: Focus;
  selected: ProfileRun;
  onSelect: (id: string) => void;
  onClear: () => void;
}

function Timeline({ profile, focus, selected, onSelect, onClear }: TimelineProps) {
  const id = useId();
  const [trackRef, trackPx] = useWidth(DEFAULT_TRACK_PX);
  const ticks = useMemo(() => timelineTicks(profile.span), [profile.span]);
  const involved = useMemo(() => focusRuns(profile, focus), [profile, focus]);
  const maxOwn = Math.max(0, ...profile.runs.map((run) => run.ownTokens));
  const gutter = Math.max(MIN_GUTTER, (profile.depth + 1) * TREE_INDENT);
  const grid = `${gutter}px minmax(0, 1fr) 92px 56px`;
  const unit = Math.min(4, STRIP_H / Math.max(1, profile.peak.alive));
  const span = profile.span;
  return (
    <section aria-labelledby={id} style={{ ...panelStyle, gap: 14 }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: '10px 16px' }}>
        <div
          style={{
            display: 'flex',
            flexWrap: 'wrap',
            alignItems: 'baseline',
            gap: '4px 12px',
            marginRight: 'auto',
            minWidth: 0,
          }}
        >
          <h2 id={id} style={sectionTitleStyle}>
            AGENT TIMELINE
          </h2>
          <span style={{ fontSize: 12, lineHeight: '18px', color: 'var(--fg3)' }}>
            Each bar is one agent's run, nested under the agent that started it. A thick bar is working, a thin line is
            waiting on a subagent. Click a row to inspect it.
          </span>
        </div>
        {focus !== 'none' && (
          <button
            type="button"
            onClick={onClear}
            style={{
              display: 'inline-flex',
              alignItems: 'center',
              gap: 6,
              height: 28,
              margin: 0,
              padding: '0 11px',
              border: '1px solid var(--border-medium)',
              borderRadius: 2,
              background: 'transparent',
              color: 'var(--fg1)',
              fontFamily: 'var(--fontFamily)',
              fontSize: 12,
              fontWeight: 500,
              whiteSpace: 'nowrap',
              cursor: 'pointer',
            }}
          >
            <Icon name="close" size={12} />
            Clear highlight
          </button>
        )}
      </div>
      <Legend />
      <div style={{ overflowX: 'auto' }}>
        <div style={{ minWidth: 980 + gutter - MIN_GUTTER }}>
          <div
            aria-hidden="true"
            style={{
              display: 'grid',
              gridTemplateColumns: grid,
              columnGap: 16,
              alignItems: 'end',
              height: 28,
              padding: '0 8px',
              borderBottom: '1px solid var(--border-medium)',
              fontFamily: MONO,
              fontSize: 10.5,
              lineHeight: '16px',
              color: 'var(--fg3)',
            }}
          >
            <span />
            <span ref={trackRef} style={{ position: 'relative', display: 'block', height: 28 }}>
              {ticks.map((tick) => (
                <span
                  key={tick.at}
                  style={{
                    position: 'absolute',
                    bottom: 5,
                    left: pct(tick.at / span),
                    transform: tick.at === 0 ? 'none' : 'translateX(-50%)',
                    whiteSpace: 'nowrap',
                  }}
                >
                  {tick.label}
                </span>
              ))}
            </span>
            <span style={{ paddingBottom: 5, textAlign: 'right' }}>tokens</span>
            <span style={{ paddingBottom: 5, textAlign: 'right' }}>cost</span>
          </div>
          <div style={{ position: 'relative' }}>
            <div
              aria-hidden="true"
              style={{
                position: 'absolute',
                top: 0,
                bottom: 0,
                left: 8 + gutter + 16,
                right: 188,
                pointerEvents: 'none',
              }}
            >
              {ticks.map((tick) => (
                <span
                  key={tick.at}
                  style={{
                    position: 'absolute',
                    top: 0,
                    bottom: 0,
                    left: pct(tick.at / span),
                    width: 1,
                    background: 'var(--chart-grid)',
                  }}
                />
              ))}
            </div>
            <div
              style={{
                display: 'grid',
                gridTemplateColumns: grid,
                columnGap: 16,
                alignItems: 'center',
                height: 40,
                padding: '0 8px',
                borderBottom: '1px solid var(--border-weak)',
              }}
            >
              <span />
              <span
                role="img"
                aria-label={`Agents running over time. Peak: ${profile.peak.alive} running, ${profile.peak.working} of them working.`}
                style={{
                  position: 'relative',
                  display: 'block',
                  height: STRIP_H,
                  borderBottom: '1px solid var(--border-medium)',
                }}
              >
                {profile.segments.map((segment) => {
                  const title = `${clock(segment.start)} to ${clock(segment.end)}: ${segment.alive} running, ${segment.working} working`;
                  const left = pct(segment.start / span);
                  const width = pct((segment.end - segment.start) / span);
                  return (
                    <Fragment key={segment.start}>
                      <span
                        title={title}
                        style={{
                          position: 'absolute',
                          bottom: 0,
                          left,
                          width,
                          height: segment.working * unit,
                          background: 'var(--track-working)',
                        }}
                      />
                      <span
                        title={title}
                        style={{
                          position: 'absolute',
                          bottom: segment.working * unit,
                          left,
                          width,
                          height: (segment.alive - segment.working) * unit,
                          background: 'var(--track-waiting)',
                        }}
                      />
                    </Fragment>
                  );
                })}
              </span>
              <span
                style={{
                  gridColumn: 'span 2',
                  display: 'flex',
                  flexDirection: 'column',
                  fontSize: 11.5,
                  lineHeight: '16px',
                  color: 'var(--fg2)',
                }}
              >
                Running at once
                <span style={{ fontFamily: MONO, fontSize: 11, color: 'var(--fg3)' }}>
                  peak {profile.peak.alive} · {profile.peak.working} working
                </span>
              </span>
            </div>
            {profile.runs.map((run) => (
              <TimelineRow
                key={run.id}
                run={run}
                profile={profile}
                focus={focus}
                involved={involved.has(run)}
                selected={run === selected}
                maxOwn={maxOwn}
                grid={grid}
                trackPx={trackPx}
                onSelect={onSelect}
              />
            ))}
          </div>
        </div>
      </div>
    </section>
  );
}

function Fact({ value, label }: { value: string; label: string }) {
  return (
    <div>
      <div style={{ fontFamily: MONO, fontSize: 15, lineHeight: '22px', color: 'var(--fg-max)' }}>{value}</div>
      <div style={{ fontSize: 11, lineHeight: '16px', color: 'var(--fg3)' }}>{label}</div>
    </div>
  );
}

const promptBoxStyle: CSSProperties = {
  margin: 0,
  padding: '10px 12px',
  maxHeight: 240,
  overflow: 'auto',
  background: 'var(--inset-bg)',
  borderRadius: 2,
  fontSize: 13,
  lineHeight: '20px',
  color: 'var(--fg1)',
  overflowWrap: 'anywhere',
};

const labelStyle: CSSProperties = { fontSize: 12, lineHeight: '18px', color: 'var(--fg2)' };

function SelectedAgent({ run, profile }: { run: ProfileRun; profile: SubagentProfile }) {
  const id = useId();
  const look = ROLE_LOOK[run.role];
  const reads = profile.reads;
  const edits = profile.edits;
  const hasRepeat = run.calls.some((call) => reads?.flagged.has(call));
  const hasEdit = run.calls.some((call) => edits?.flagged.has(call));
  const rows = tokenBreakdown(run, profile);
  const maxRow = Math.max(0, ...rows.map((row) => row.tokens));
  const own = formatTokens(run.ownTokens);
  const handoff = run.passThrough ? run.handoff : null;
  const similarity = handoff ? Math.round(handoff.similarity * 100) : 0;
  const words = useMemo(() => {
    let offset = 0;
    return (handoff?.words || []).map((word) => {
      const at = offset;
      offset += word.text.length + 1;
      return { ...word, at };
    });
  }, [handoff]);
  return (
    <section aria-labelledby={id} style={{ ...panelStyle, gap: 14 }}>
      <div style={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: '4px 12px' }}>
        <h2 id={id} style={sectionTitleStyle}>
          SELECTED AGENT
        </h2>
        <span style={asideStyle}>
          {run.parent ? `started by ${quoted(run.parent)} at ${clock(run.start)}` : 'the main session'}
        </span>
      </div>
      <div style={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: '8px 10px' }}>
        <span
          style={{
            width: 14,
            height: 10,
            flex: 'none',
            borderRadius: 2,
            background: look.solid,
            border: `1px solid ${look.solid}`,
          }}
        />
        <span style={{ fontSize: 16, lineHeight: '22px', fontWeight: 500, color: 'var(--fg-max)' }}>{run.name}</span>
        {run.agent && <AgentPill name={run.agent} />}
        {run.model && <ModelPill name={run.model} />}
        <Badge tone="neutral">{`depth ${run.depth}`}</Badge>
        {run.passThrough && <Badge tone="warning">pass-through</Badge>}
        {hasRepeat && <Badge tone="warning">identical read</Badge>}
        {hasEdit && <Badge tone="error">same-file edit</Badge>}
      </div>
      <div style={{ display: 'grid', gridTemplateColumns: 'repeat(auto-fit, minmax(140px, 1fr))', gap: '12px 24px' }}>
        <Fact value={`${clock(run.start)} → ${clock(run.end)}`} label="ran, into the session" />
        <Fact value={formatDuration(run.end - run.start)} label="wall time" />
        <Fact value={own} label="its own tokens" />
        <Fact value={formatTokens(run.totalTokens)} label="with its subagents" />
        <Fact value={formatEstimate(run.cost)} label="estimated cost, its own" />
      </div>
      <div
        style={{
          display: 'grid',
          gridTemplateColumns: 'repeat(auto-fit, minmax(min(440px, 100%), 1fr))',
          gap: '20px 32px',
          alignItems: 'start',
        }}
      >
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8, minWidth: 0 }}>
          <span style={labelStyle}>{run.parent ? `Assignment from ${quoted(run.parent)}` : 'Your request'}</span>
          <p
            style={{
              ...promptBoxStyle,
              border: '1px solid var(--border-weak)',
              whiteSpace: 'pre-wrap',
              color: run.prompt ? 'var(--fg1)' : 'var(--fg3)',
            }}
          >
            {run.prompt || 'Not recorded.'}
          </p>
          {handoff && (
            <>
              <span style={{ ...labelStyle, marginTop: 6 }}>
                Handed to {quoted(handoff.to)} at {clock(handoff.to.start)}
              </span>
              <p style={{ ...promptBoxStyle, border: '1px solid var(--border-medium)' }}>
                {words.map((word) => (
                  <Fragment key={word.at}>
                    <span
                      style={{
                        padding: '0 1px',
                        borderRadius: 2,
                        background: word.changed ? 'var(--diff-bg)' : 'transparent',
                        color: word.changed ? 'var(--warning-text)' : 'var(--fg1)',
                      }}
                    >
                      {word.text}
                    </span>{' '}
                  </Fragment>
                ))}
              </p>
              <div style={{ display: 'flex', alignItems: 'center', gap: 10 }}>
                <div
                  role="img"
                  aria-label={`${similarity}% the same as the assignment it received.`}
                  style={{
                    position: 'relative',
                    width: 120,
                    height: 6,
                    flex: 'none',
                    background: 'var(--share-track)',
                    borderRadius: 1,
                  }}
                >
                  <div
                    style={{
                      position: 'absolute',
                      top: 0,
                      bottom: 0,
                      left: 0,
                      width: `${similarity}%`,
                      background: 'var(--warning-main)',
                      borderRadius: 1,
                    }}
                  />
                </div>
                <span style={labelStyle}>
                  {similarity}% the same as the assignment it received. Only the highlighted words are new.
                </span>
              </div>
            </>
          )}
          <p style={{ margin: '6px 0 0', fontSize: 13, lineHeight: '20px', color: 'var(--fg1)' }}>
            {runVerdict(run, profile)}
          </p>
        </div>
        <div style={{ display: 'flex', flexDirection: 'column', gap: 8, minWidth: 0 }}>
          <span style={labelStyle}>Where its own {own} tokens went</span>
          {rows.length === 0 ? (
            <span style={{ fontSize: 12, lineHeight: '18px', color: 'var(--fg3)' }}>No token usage recorded.</span>
          ) : (
            <div style={{ display: 'flex', flexDirection: 'column' }}>
              {rows.map((row) => (
                <div
                  key={row.key}
                  style={{
                    display: 'grid',
                    gridTemplateColumns: 'minmax(0, 1fr) minmax(60px, 160px) 52px 40px',
                    columnGap: 10,
                    alignItems: 'center',
                    height: 28,
                    borderBottom: '1px solid var(--border-weak)',
                  }}
                >
                  <span
                    title={row.label}
                    style={{
                      minWidth: 0,
                      overflow: 'hidden',
                      textOverflow: 'ellipsis',
                      whiteSpace: 'nowrap',
                      fontFamily: MONO,
                      fontSize: 11.5,
                      color: 'var(--fg1)',
                    }}
                  >
                    {row.label}
                  </span>
                  <span
                    style={{
                      position: 'relative',
                      display: 'block',
                      height: 6,
                      background: 'var(--bar-track)',
                      borderRadius: 1,
                    }}
                  >
                    <span
                      style={{
                        position: 'absolute',
                        top: 0,
                        bottom: 0,
                        left: 0,
                        width: pct(maxRow > 0 ? row.tokens / maxRow : 0),
                        background: row.tone === 'output' ? look.solid : TONE_COLOR[row.tone],
                        borderRadius: 1,
                      }}
                    />
                  </span>
                  <span style={{ textAlign: 'right', fontFamily: MONO, fontSize: 11.5, color: 'var(--fg1)' }}>
                    {formatTokens(row.tokens)}
                  </span>
                  <span style={{ textAlign: 'right', fontFamily: MONO, fontSize: 11, color: 'var(--fg3)' }}>
                    {run.ownTokens > 0 ? `${Math.round((row.tokens / run.ownTokens) * 100)}%` : NO_VALUE}
                  </span>
                </div>
              ))}
            </div>
          )}
          <span style={{ fontSize: 12, lineHeight: '18px', color: 'var(--fg3)' }}>
            {run.children.length > 0
              ? `The agents it started used another ${formatTokens(run.totalTokens - run.ownTokens)} tokens, not counted here.`
              : 'It started no subagents.'}{' '}
            Tool rows are estimates at about 4 characters of result per token. Context is the rest of its input.
          </span>
        </div>
      </div>
    </section>
  );
}

interface SessionViewSwitchProps {
  conversationId: string;
  view: ConversationView;
  subagents: number;
  onChange: (view: ConversationView) => void;
}

/** The Transcript | Subagents switch in the session toolbar. */
export function SessionViewSwitch({ conversationId, view, subagents, onChange }: SessionViewSwitchProps) {
  const option = (target: ConversationView, label: string, extra?: ReactNode) => {
    const active = view === target;
    return (
      <a
        href={conversationViewPath(conversationId, target)}
        aria-current={active ? 'page' : undefined}
        onClick={(event) => {
          if (!isPlainLeftClick(event)) return;
          event.preventDefault();
          if (!active) onChange(target);
        }}
        style={{
          display: 'inline-flex',
          alignItems: 'center',
          gap: 6,
          height: 26,
          padding: '0 11px',
          borderLeft: target === 'subagents' ? '1px solid var(--border-medium)' : undefined,
          background: active ? 'var(--action-selected)' : 'transparent',
          color: active ? 'var(--fg-max)' : 'var(--fg2)',
          fontSize: 12,
          fontWeight: 500,
          textDecoration: 'none',
          whiteSpace: 'nowrap',
        }}
      >
        {label}
        {extra}
      </a>
    );
  };
  return (
    <nav
      aria-label="Session view"
      style={{
        display: 'inline-flex',
        border: '1px solid var(--border-medium)',
        borderRadius: 2,
        overflow: 'hidden',
      }}
    >
      {option('transcript', 'Transcript')}
      {option(
        'subagents',
        'Subagents',
        <span style={{ fontFamily: MONO, fontSize: 11, color: 'var(--fg2)' }}>{subagents}</span>,
      )}
    </nav>
  );
}

export function SubagentProfiler({ profile }: { profile: SubagentProfile }) {
  const [focusState, setFocus] = useState<Focus>('none');
  const [selectedId, setSelectedId] = useState<string | null>(null);
  // A live refresh can drop the finding or the run that was picked.
  const focus = findingSelection(profile, focusState) ? focusState : 'none';
  const selected = (selectedId && profile.byId.get(selectedId)) || defaultSelection(profile);
  const toggle = (next: Focus) => {
    if (focus === next) {
      setFocus('none');
      return;
    }
    setFocus(next);
    const pick = findingSelection(profile, next);
    if (pick) setSelectedId(pick.id);
  };
  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 24 }}>
      <div
        style={{
          display: 'flex',
          flexWrap: 'wrap',
          alignItems: 'flex-end',
          justifyContent: 'space-between',
          gap: '8px 24px',
        }}
      >
        <div style={{ display: 'flex', flexDirection: 'column', gap: 4, minWidth: 0 }}>
          <h1 style={{ margin: 0, fontSize: 20, lineHeight: '26px', fontWeight: 500, color: 'var(--fg-max)' }}>
            Subagent profiler
          </h1>
          <p style={{ margin: 0, fontSize: 13, lineHeight: '20px', color: 'var(--fg2)' }}>
            What did all those subagents actually do?
          </p>
        </div>
        <span
          title={ESTIMATED_COST_TOOLTIP}
          style={{
            display: 'inline-flex',
            alignItems: 'center',
            gap: 6,
            fontSize: 12,
            lineHeight: '18px',
            color: 'var(--fg3)',
          }}
        >
          <Icon name="info" size={13} />
          Costs are estimates at published model rates.
        </span>
      </div>
      <SessionStats profile={profile} />
      <Findings profile={profile} focus={focus} onToggle={toggle} />
      <Timeline
        profile={profile}
        focus={focus}
        selected={selected}
        onSelect={setSelectedId}
        onClear={() => setFocus('none')}
      />
      <SelectedAgent run={selected} profile={profile} />
    </div>
  );
}
