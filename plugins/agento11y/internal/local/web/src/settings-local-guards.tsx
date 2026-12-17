import { useState } from 'react';
import { Notice, SURFACE_BG, SurfaceCard } from './notices';
import { isPlainLeftClick } from './routing';
import { Mono } from './settings-model';
import { Icon } from './shell';
import type { GuardPack, GuardsFile, ReplayCommand } from './types';

export function replayPath(pack?: string) {
  return pack ? `/security/replay?pack=${encodeURIComponent(pack)}` : '/security/replay';
}

export interface LocalGuardsUpdate {
  enabled?: boolean;
  packs?: Record<string, boolean>;
}

export interface SettingsLocalGuardsProps {
  data: GuardsFile | null;
  enabled: boolean;
  busy: boolean;
  error: string | null;
  onChange: (body: LocalGuardsUpdate) => void;
  commands?: Record<string, ReplayCommand[]>;
  onOpenReplay?: (pack?: string) => void;
}

export function SettingsLocalGuardsCard({
  data,
  enabled,
  busy,
  error,
  onChange,
  commands,
  onOpenReplay,
}: SettingsLocalGuardsProps) {
  const packs = data?.packs || [];
  const compileErrors = (data?.errors || []).filter(Boolean);

  return (
    <SurfaceCard id="guard-packs" style={{ padding: '4px 20px 12px', marginBottom: 16, background: SURFACE_BG }}>
      <div
        style={{
          display: 'flex',
          justifyContent: 'space-between',
          alignItems: 'flex-start',
          gap: 32,
          padding: '16px 0 2px',
        }}
      >
        <div style={{ minWidth: 0, overflowWrap: 'anywhere' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <span
              style={{
                width: 18,
                height: 2,
                borderRadius: 999,
                background: 'var(--brand-orange)',
              }}
            />
            <span
              style={{
                fontSize: 11,
                fontWeight: 700,
                letterSpacing: '.08em',
                textTransform: 'uppercase',
                color: 'var(--fg3)',
              }}
            >
              Guards
            </span>
          </div>
          <div
            style={{
              fontSize: 12,
              lineHeight: 1.5,
              color: 'var(--fg3)',
              padding: '8px 0 0',
              maxWidth: 520,
            }}
          >
            Local packs can block tool calls or redact their arguments. They apply only to calls checked by agento11y.
            Turn this on, then select your packs. Rules are saved in <Mono>{data?.path || 'guards.toml'}</Mono>.
          </div>
          <div style={{ fontSize: 12, lineHeight: 1.5, color: 'var(--fg3)', marginTop: 12, maxWidth: 520 }}>
            For help, paste this into your coding agent:
            <blockquote style={{ margin: '6px 0 0', color: 'var(--fg2)', userSelect: 'text' }}>
              Run <Mono>agento11y skills show setup-local-guards</Mono> and follow it to help me choose, configure, and
              test local guard packs.
            </blockquote>
          </div>
        </div>
        <Switch
          label="Enable guards"
          checked={enabled}
          disabled={busy || !data}
          onToggle={() => {
            if (enabled) {
              const packsOff = Object.fromEntries(packs.map((pack) => [pack.id, false]));
              onChange({ enabled: false, packs: packsOff });
              return;
            }
            onChange({ enabled: true });
          }}
        />
      </div>
      {error && (
        <div style={{ padding: '4px 0 10px' }}>
          <Notice kind="error" title="Could not update guards">
            {error}
          </Notice>
        </div>
      )}
      {compileErrors.length > 0 && (
        <div style={{ padding: '4px 0 10px' }}>
          <Notice kind="warning" title="Some rules did not compile">
            {compileErrors.join('; ')}
          </Notice>
        </div>
      )}
      {packs.map((pack) => (
        <PackRow
          key={pack.id}
          pack={pack}
          commands={commands?.[pack.id]}
          disabled={busy}
          onToggle={enabled ? (on) => onChange({ packs: { [pack.id]: on } }) : undefined}
          onOpenReplay={onOpenReplay}
        />
      ))}
    </SurfaceCard>
  );
}

function PackRow({
  pack,
  commands,
  disabled,
  onToggle,
  onOpenReplay,
}: {
  pack: GuardPack;
  commands?: ReplayCommand[];
  disabled: boolean;
  onToggle?: (enabled: boolean) => void;
  onOpenReplay?: (pack?: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const deny = pack.kind === 'deny';
  const excluded = pack.excluded ?? [];
  const preview = excluded.length
    ? (commands ?? []).filter((command) => !excluded.includes(command.id)).map((command) => command.label)
    : (pack.preview ?? []);
  const previewId = `pack-preview-${pack.id}`;
  return (
    <div
      style={{
        padding: '16px 0',
        borderTop: '1px solid var(--border-weak)',
      }}
    >
      <div
        style={{
          display: 'flex',
          justifyContent: 'space-between',
          alignItems: 'flex-start',
          gap: '12px 24px',
          flexWrap: 'wrap',
        }}
      >
        <div style={{ minWidth: 0, flex: '1 1 260px', overflowWrap: 'anywhere' }}>
          <div style={{ display: 'flex', alignItems: 'center', gap: 8 }}>
            <Icon name={deny ? 'ban' : 'shield'} size={14} style={{ color: 'var(--fg2)' }} />
            <div style={{ fontSize: 14, fontWeight: 500, color: 'var(--fg1)' }}>{pack.title}</div>
            {preview.length > 0 && (
              <button
                type="button"
                className="pack-preview-toggle"
                aria-expanded={open}
                aria-controls={previewId}
                aria-label={`View ${pack.title}`}
                onClick={() => setOpen((v) => !v)}
                style={{
                  display: 'inline-flex',
                  alignItems: 'center',
                  gap: 2,
                  border: 'none',
                  background: 'none',
                  padding: 0,
                  fontSize: 12,
                  fontWeight: 500,
                  cursor: 'pointer',
                }}
              >
                view
                <Icon name={open ? 'chevron' : 'cright'} size={12} />
              </button>
            )}
          </div>
          <div
            style={{
              fontSize: 12,
              lineHeight: 1.5,
              color: 'var(--fg3)',
              maxWidth: 460,
              marginTop: 4,
            }}
          >
            {pack.description}
          </div>
          {excluded.length > 0 ? (
            <div style={{ color: 'var(--fg2)', marginTop: 6, fontSize: 12, lineHeight: 1.5 }}>
              Excluded from this pack:{' '}
              <Mono>
                {excluded.map((id) => commands?.find((command) => command.id === id)?.label ?? id).join('; ')}
              </Mono>
              <div>Turning this pack off and back on restores all its commands.</div>
            </div>
          ) : pack.detail ? (
            <div
              style={{
                fontSize: 11.5,
                color: 'var(--fg3)',
                fontFamily: 'var(--fontFamilyMonospace)',
                marginTop: 6,
              }}
            >
              {pack.detail}
            </div>
          ) : null}
          {pack.readOnly && (
            <div style={{ color: 'var(--fg2)', marginTop: 6, fontSize: 12 }}>
              Guard Replay can’t edit this pack. Check its definition in <Mono>guards.toml</Mono>.
            </div>
          )}
        </div>
        {!onToggle && pack.enabled && <span style={{ fontSize: 12, color: 'var(--fg2)' }}>Selected, guards off</span>}
        {!pack.enabled && !pack.readOnly && (
          <a
            href={replayPath(pack.id)}
            aria-label={`Try in Guard Replay: ${pack.title}`}
            onClick={(event) => {
              if (!onOpenReplay || !isPlainLeftClick(event)) return;
              event.preventDefault();
              onOpenReplay(pack.id);
            }}
            style={{ display: 'inline-flex', alignItems: 'center', gap: 5, fontSize: 13, color: 'var(--fg-link)' }}
          >
            <Icon name="play" size={14} />
            Try in Guard Replay
          </a>
        )}
        {onToggle && (
          <Switch
            label={pack.title}
            checked={pack.enabled}
            disabled={disabled}
            onToggle={() => onToggle(!pack.enabled)}
          />
        )}
      </div>
      {open && preview.length > 0 && (
        <ul
          id={previewId}
          style={{
            margin: '10px 0 0',
            padding: '10px 12px',
            maxHeight: 160,
            overflow: 'auto',
            listStyle: 'none',
            borderRadius: 8,
            background: 'var(--bg-canvas)',
            border: '1px solid var(--border-weak)',
          }}
        >
          {preview.map((item) => (
            <li
              key={item}
              style={{
                fontSize: 11.5,
                lineHeight: 1.6,
                color: 'var(--fg2)',
                fontFamily: 'var(--fontFamilyMonospace)',
              }}
            >
              {item}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

function Switch({
  label,
  checked,
  disabled,
  onToggle,
}: {
  label: string;
  checked: boolean;
  disabled: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-label={label}
      aria-checked={checked}
      disabled={disabled}
      onClick={onToggle}
      style={{
        position: 'relative',
        width: 38,
        height: 22,
        borderRadius: 9999,
        border: 'none',
        cursor: disabled ? 'not-allowed' : 'pointer',
        padding: 0,
        flexShrink: 0,
        opacity: disabled ? 0.55 : 1,
        background: checked ? 'var(--primary-main)' : 'var(--toggle-off-bg)',
        transition: 'background .15s',
      }}
    >
      <span
        style={{
          position: 'absolute',
          top: 3,
          left: 3,
          width: 16,
          height: 16,
          borderRadius: '50%',
          background: 'var(--toggle-knob-bg)',
          boxShadow: 'var(--toggle-knob-shadow)',
          transform: checked ? 'translateX(16px)' : 'translateX(0)',
          transition: 'transform .15s',
        }}
      />
    </button>
  );
}
