import { useEffect, useRef, useState } from 'react';
import type { MemoryText } from './memory-api';
import { fieldInput } from './routing';
import { Icon } from './shell';

interface MemoryEditorProps {
  initial: MemoryText;
  directory: string;
  onCancel: () => void;
  onSave: (text: MemoryText) => Promise<void>;
  hint?: string;
  manual?: boolean;
}

export function MemoryEditor({ initial, directory, onCancel, onSave, hint, manual }: MemoryEditorProps) {
  const [problem, setProblem] = useState(initial.problem);
  const [fix, setFix] = useState(initial.fix);
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const problemRef = useRef<HTMLTextAreaElement>(null);
  const fixRef = useRef<HTMLTextAreaElement>(null);
  useEffect(() => {
    problemRef.current?.focus();
  }, []);
  const field = {
    ...fieldInput,
    height: 'auto',
    resize: 'vertical',
    padding: '7px 10px',
    lineHeight: 1.5,
    outline: undefined,
    background: 'var(--mono-input-bg)',
  } as const;
  const title = manual ? 'Save fix to memory' : 'Edit memory';
  return (
    <form
      aria-label={title}
      style={{
        display: 'grid',
        gridTemplateColumns: 'minmax(0, 1fr)',
        gap: 12,
        padding: '14px 16px 16px',
        maxWidth: 680,
        background: 'var(--bg-secondary)',
        border: '1px solid var(--border-medium)',
        borderRadius: 2,
        color: 'var(--fg2)',
        fontSize: 12,
        lineHeight: 1.5,
        overflowWrap: 'anywhere',
      }}
      onKeyDown={(e) => {
        if (e.key === 'Escape' && !busy) {
          e.stopPropagation();
          onCancel();
        }
      }}
      onSubmit={async (e) => {
        e.preventDefault();
        if (busy) return;
        for (const [label, value, ref] of [
          ['problem', problem, problemRef],
          ['fix', fix, fixRef],
        ] as const) {
          if (!value.trim() || new TextEncoder().encode(value).length > 8192) {
            setError(!value.trim() ? `Enter a ${label}.` : `Shorten the ${label} to 8,192 bytes or fewer.`);
            ref.current?.focus();
            return;
          }
        }
        setBusy(true);
        setError('');
        try {
          await onSave({ problem: problem.trim(), fix: fix.trim() });
        } catch (e) {
          setError(e instanceof Error ? e.message : 'Could not save this fix. Try again.');
        } finally {
          setBusy(false);
        }
      }}
    >
      <div>
        <strong style={{ color: 'var(--fg-max)', fontSize: 13 }}>{title}</strong>
        {hint && <div>{hint}</div>}
      </div>
      <label>
        Problem
        <textarea
          ref={problemRef}
          rows={1}
          required
          disabled={busy}
          style={field}
          value={problem}
          onChange={(e) => setProblem(e.target.value)}
        />
      </label>
      <label>
        Fix
        <textarea
          ref={fixRef}
          rows={3}
          required
          disabled={busy}
          style={field}
          value={fix}
          onChange={(e) => setFix(e.target.value)}
        />
      </label>
      <div>
        Applies to <Icon name="folder" size={14} /> <code>{directory}</code>
        <div>Agents working here or in a folder below it can find approved fixes.</div>
      </div>
      {manual && (
        <div style={{ fontFamily: 'var(--fontFamilyMonospace)' }}>
          Expires in 90 days · Links back to this session · Stored on this machine
        </div>
      )}
      {error && (
        <div role="alert" style={{ color: 'var(--error-text)' }}>
          {error}
        </div>
      )}
      <div style={{ display: 'flex', justifyContent: 'end', gap: 8 }}>
        <button type="button" className="export-dialog-button" disabled={busy} onClick={onCancel}>
          Cancel
        </button>
        <button type="submit" className="export-dialog-button export-dialog-primary" disabled={busy}>
          {busy ? 'Saving…' : manual ? 'Save fix' : 'Save changes'}
        </button>
      </div>
    </form>
  );
}
