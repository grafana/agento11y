import { useEffect, useState } from 'react';
import { formatInteger } from './formatters';
import { replayRequest } from './guard-replay-state';
import { Notice, PageHero, PageShell, Stack, SurfaceCard } from './notices';
import { isPlainLeftClick } from './routing';
import { GuardActivity } from './security-activity';
import { replayPath, SettingsLocalGuardsCard, type SettingsLocalGuardsProps } from './settings-local-guards';
import { Badge } from './shell';
import type { ReplayBaseline } from './types';

interface SecurityViewProps {
  localGuards: SettingsLocalGuardsProps | null;
  configError: string | null;
  onOpenReplay?: (pack?: string) => void;
  onOpenConversation?: (c: { id: string }) => void;
}

export function SecurityView({ localGuards, configError, onOpenReplay, onOpenConversation }: SecurityViewProps) {
  const [scope, setScope] = useState<ReplayBaseline | null>();
  useEffect(() => {
    const controller = new AbortController();
    replayRequest<ReplayBaseline>({ op: 'scope' }, controller.signal)
      .then((body) => {
        if (!controller.signal.aborted) setScope(body);
      })
      .catch(() => {
        if (!controller.signal.aborted) setScope(null);
      });
    return () => controller.abort();
  }, []);
  const coverage = scope?.coverage;
  const agents = coverage?.agents?.map((agent) => agent.label).join(', ');
  return (
    <PageShell maxWidth={1400}>
      <PageHero title="Security" desc="Local guards" />
      <a
        href={replayPath()}
        aria-labelledby="guard-replay-title"
        onClick={(event) => {
          if (!onOpenReplay || !isPlainLeftClick(event)) return;
          event.preventDefault();
          onOpenReplay();
        }}
        style={{ display: 'block', marginBottom: 18, textDecoration: 'none' }}
      >
        <SurfaceCard style={{ padding: '16px 20px', fontSize: 13, lineHeight: 1.5, color: 'var(--fg2)' }}>
          <Stack direction="row" wrap="wrap" align="center" gap={8} style={{ marginBottom: 6 }}>
            <h2 id="guard-replay-title" style={{ margin: 0, fontSize: 16, fontWeight: 600, color: 'var(--fg-max)' }}>
              Test guard packs with Guard Replay before you turn them on
            </h2>
            <Badge tone="warning">Experimental</Badge>
          </Stack>
          Replay the last 30 days of tool calls against guard packs and see what would have been blocked or redacted.
          Nothing is blocked while you experiment.
          <div style={{ marginTop: 8, fontSize: 12, color: 'var(--fg3)', overflowWrap: 'anywhere' }}>
            {coverage ? (
              <>
                {formatInteger(coverage.calls)} recorded tool {coverage.calls === 1 ? 'call' : 'calls'} ·{' '}
                {formatInteger(coverage.sessions)} {coverage.sessions === 1 ? 'session' : 'sessions'}
                {agents && ` · ${agents}`}
              </>
            ) : scope === undefined ? (
              'Counting recorded tool calls…'
            ) : (
              'Recorded tool call counts are unavailable.'
            )}
          </div>
        </SurfaceCard>
      </a>
      {/* Outside the config conditional, so a config load does not remount it. */}
      <GuardActivity onOpenConversation={onOpenConversation} />
      {!localGuards ? (
        configError ? (
          <Notice kind="error" title="Failed to load security settings">
            {configError}
          </Notice>
        ) : (
          <Notice kind="info" title="Loading security…">
            Reading config.env.
          </Notice>
        )
      ) : (
        <>
          {!localGuards.data && !localGuards.error && (
            <Notice kind="info" title="Loading guard packs…">
              Reading local guard rules.
            </Notice>
          )}
          <SettingsLocalGuardsCard {...localGuards} commands={scope?.commands} onOpenReplay={onOpenReplay} />
        </>
      )}
    </PageShell>
  );
}
