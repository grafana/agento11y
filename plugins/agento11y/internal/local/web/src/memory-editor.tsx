import { useEffect, useId, useRef, useState } from 'react';
import { exceedsMemoryLimit, type MemoryEdit, type MemoryNote, type MemoryScope } from './memory-api';
import { fieldInput } from './routing';
import { Icon } from './shell';

export function ScopePreview({ scope, id }: { scope: MemoryScope; id?: string }) {
  return (
    <div id={id} style={{ color: 'var(--fg2)', fontSize: 12, lineHeight: 1.5 }}>
      <Icon name="folder" size={13} /> Applies to <code>{scope.directory}</code> and its subdirectories.
      {scope.worktrees && (
        <div>
          Also applies to the corresponding directory and its subdirectories in verified linked Git worktrees of this
          local repository.
        </div>
      )}
    </div>
  );
}

type MemoryEditorProps = { onCancel: () => void } & (
  | { manual: true; initial: string; scope: MemoryScope; onSave: (content: string) => Promise<void> }
  | { manual?: false; initial: MemoryNote; onSave: (text: MemoryEdit) => Promise<void> }
);

export function MemoryEditor(props: MemoryEditorProps) {
  const { manual, onCancel } = props;
  const content = props.manual ? props.initial : props.initial.content;
  // Older notes could have two full 8 KiB fields. Keep them editable without truncating either one.
  const legacy =
    !props.manual && props.initial.problem && props.initial.fix && exceedsMemoryLimit(content) ? props.initial : null;
  const [text, setText] = useState(legacy?.problem ?? content);
  const [fix, setFix] = useState(legacy?.fix ?? '');
  const [error, setError] = useState<{ message: string; field?: string }>();
  const [busy, setBusy] = useState(false);
  const textRef = useRef<HTMLTextAreaElement>(null);
  const fixRef = useRef<HTMLTextAreaElement>(null);
  const limitID = useId();
  const errorID = useId();
  useEffect(() => {
    textRef.current?.focus();
  }, []);
  const fields = [{ label: legacy ? 'Problem' : 'Note', value: text, setValue: setText, ref: textRef }];
  if (legacy) fields.push({ label: 'Fix', value: fix, setValue: setFix, ref: fixRef });
  const field = {
    ...fieldInput,
    height: 'auto',
    resize: 'vertical',
    padding: '7px 10px',
    lineHeight: 1.5,
    outline: undefined,
    background: 'var(--mono-input-bg)',
  } as const;
  const title = manual ? 'Save memory' : 'Edit memory';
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
        for (const { label, value, ref } of fields) {
          if (!value.trim() || exceedsMemoryLimit(value)) {
            const name = label.toLowerCase();
            setError({
              field: label,
              message: !value.trim() ? `Enter a ${name}.` : `Shorten the ${name} to 8,192 bytes or fewer.`,
            });
            ref.current?.focus();
            return;
          }
        }
        setBusy(true);
        setError(undefined);
        try {
          if (props.manual) await props.onSave(text.trim());
          else await props.onSave(legacy ? { problem: text.trim(), fix: fix.trim() } : { content: text.trim() });
        } catch (e) {
          setError({ message: e instanceof Error ? e.message : 'Could not save this note. Try again.' });
        } finally {
          setBusy(false);
        }
      }}
    >
      <div>
        <strong style={{ color: 'var(--fg-max)', fontSize: 13 }}>{title}</strong>
        <div>
          {props.manual
            ? 'Agents can send this note to their model providers, even in Local only mode.'
            : props.initial.status === 'pending'
              ? 'Saving changes does not approve this suggestion.'
              : 'Editing does not extend the expiry date.'}
        </div>
      </div>
      {fields.map(({ label, value, setValue, ref }) => (
        <label key={label}>
          {label}
          <textarea
            ref={ref}
            rows={5}
            required
            aria-invalid={error?.field === label}
            aria-describedby={error?.field === label ? `${limitID} ${errorID}` : limitID}
            disabled={busy}
            style={field}
            value={value}
            onChange={(e) => {
              setValue(e.target.value);
              if (error?.field === label) setError(undefined);
            }}
          />
        </label>
      ))}
      <div id={limitID}>
        {legacy ? 'This older note allows up to 8,192 UTF-8 bytes per field.' : 'Up to 8,192 UTF-8 bytes'}
      </div>
      {error && (
        <div id={errorID} role="alert" style={{ color: 'var(--error-text)' }}>
          {error.message}
        </div>
      )}
      <ScopePreview scope={props.manual ? props.scope : props.initial} />
      {manual && (
        <div style={{ fontFamily: 'var(--fontFamilyMonospace)' }}>
          Expires in 90 days · Links back to this session · Stored on this machine
        </div>
      )}
      <div style={{ display: 'flex', justifyContent: 'end', gap: 8 }}>
        <button type="button" className="export-dialog-button" disabled={busy} onClick={onCancel}>
          Cancel
        </button>
        <button type="submit" className="export-dialog-button export-dialog-primary" disabled={busy}>
          {busy ? 'Saving…' : manual ? 'Save memory' : 'Save changes'}
        </button>
      </div>
    </form>
  );
}
