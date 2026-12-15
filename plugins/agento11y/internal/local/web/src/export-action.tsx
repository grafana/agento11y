import type { CSSProperties, KeyboardEvent as ReactKeyboardEvent, ReactNode } from 'react';
import { useEffect, useId, useRef, useState } from 'react';
import { Icon } from './shell';
import { type ExportMessage, formatTranscript, TRANSCRIPT_FILENAME, transcriptMessages } from './transcript-export';
import type { ConversationDetail } from './types';

/** Saves content as a file through a temporary object URL. */
export function downloadFile(content: string, filename: string, type: string): void {
  const url = URL.createObjectURL(new Blob([content], { type }));
  const anchor = document.createElement('a');
  anchor.href = url;
  anchor.download = filename;
  document.body.appendChild(anchor);
  anchor.click();
  anchor.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

export const REDACT_PATH = '/api/v1/transcripts:redact';

class RedactionError extends Error {
  constructor(
    message: string,
    readonly transient: boolean,
  ) {
    super(message);
  }
}

/**
 * Sends only the message strings to this viewer's own receiver. A redirect
 * would send them somewhere else, so it fails the request instead.
 */
async function redactTexts(texts: string[], signal: AbortSignal): Promise<string[]> {
  let response: Response;
  try {
    response = await fetch(REDACT_PATH, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ messages: texts }),
      redirect: 'error',
      cache: 'no-store',
      credentials: 'same-origin',
      signal,
    });
  } catch {
    throw new RedactionError('Could not reach the local receiver to redact the transcript.', true);
  }
  if (response.status === 413) {
    throw new RedactionError('The transcript is too large to redact. The local receiver accepts up to 4 MiB.', false);
  }
  if (!response.ok) {
    const transient = response.status >= 500 || response.status === 408 || response.status === 429;
    throw new RedactionError(
      `The local receiver could not redact the transcript (HTTP ${response.status}).`,
      transient,
    );
  }
  let body: unknown;
  try {
    body = await response.json();
  } catch {
    body = null;
  }
  const messages = (body as { messages?: unknown } | null)?.messages;
  if (
    !Array.isArray(messages) ||
    messages.length !== texts.length ||
    !messages.every((message) => typeof message === 'string')
  ) {
    throw new RedactionError('The local receiver returned an unexpected redaction result.', false);
  }
  return messages;
}

interface ExportActionProps {
  conversationId: string;
  /** The selected session's detail; read once when the Markdown dialog opens. */
  detail: ConversationDetail | null;
  /** False until the selected session's detail has loaded. */
  ready: boolean;
  onDownloadJSON: () => void;
  buttonStyle: CSSProperties;
}

/**
 * The toolbar's Export disclosure. Markdown opens a reviewed transcript; JSON
 * downloads the diagnostic record unchanged.
 */
export function ExportAction({ conversationId, detail, ready, onDownloadJSON, buttonStyle }: ExportActionProps) {
  const [open, setOpen] = useState(false);
  const [dialogOpen, setDialogOpen] = useState(false);
  const [redact, setRedact] = useState(true);
  const [preview, setPreview] = useState<PreviewState>({ status: 'preparing' });
  const wrapperRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  // The messages as they were when the dialog opened. Live updates replace
  // detail, but the reviewed text must not change under the reader.
  const snapshotRef = useRef<ExportMessage[]>([]);
  const seqRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);
  const returnFocusRef = useRef(false);
  const panelId = useId();
  const jsonNoteId = useId();

  const cancelPending = () => {
    seqRef.current++;
    abortRef.current?.abort();
    abortRef.current = null;
  };

  // A choice made for one session must not apply to the next.
  // biome-ignore lint/correctness/useExhaustiveDependencies: conversationId is the reset key.
  useEffect(() => {
    cancelPending();
    setOpen(false);
    setDialogOpen(false);
  }, [conversationId, ready]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: Runs once, on unmount.
  useEffect(() => cancelPending, []);

  // While the modal is open the trigger is inert and cannot take focus, so
  // focus moves only after the dialog has closed.
  useEffect(() => {
    if (dialogOpen || !returnFocusRef.current) return;
    returnFocusRef.current = false;
    triggerRef.current?.focus();
  }, [dialogOpen]);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (event: PointerEvent) => {
      if (!wrapperRef.current?.contains(event.target as Node)) setOpen(false);
    };
    document.addEventListener('pointerdown', onPointerDown);
    return () => document.removeEventListener('pointerdown', onPointerDown);
  }, [open]);

  const prepare = (messages: ExportMessage[], redacted: boolean) => {
    cancelPending();
    const seq = seqRef.current;
    if (messages.length === 0) {
      setPreview({ status: 'empty' });
      return;
    }
    // A throw here would leave the dialog waiting with no explanation.
    const show = (texts?: string[]) => {
      try {
        setPreview({ status: 'ready', text: formatTranscript(messages, texts) });
      } catch {
        setPreview({ status: 'failed', message: 'The transcript could not be formatted.' });
      }
    };
    if (!redacted) {
      show();
      return;
    }
    setPreview({ status: 'preparing' });
    const controller = new AbortController();
    abortRef.current = controller;
    redactTexts(
      messages.map((message) => message.text),
      controller.signal,
    ).then(
      (texts) => {
        if (seqRef.current !== seq) return;
        abortRef.current = null;
        show(texts);
      },
      (error: unknown) => {
        if (seqRef.current !== seq) return;
        abortRef.current = null;
        const failure =
          error instanceof RedactionError ? error : new RedactionError('The transcript could not be redacted.', false);
        setPreview({
          status: 'failed',
          message: failure.message,
          retry: failure.transient ? () => prepare(messages, true) : undefined,
        });
      },
    );
  };

  const closeMenu = (refocus: boolean) => {
    setOpen(false);
    if (refocus) triggerRef.current?.focus();
  };
  const onKeyDown = (event: ReactKeyboardEvent) => {
    if (event.key !== 'Escape' || !open) return;
    event.preventDefault();
    event.stopPropagation();
    closeMenu(true);
  };
  const openMarkdown = () => {
    setOpen(false);
    snapshotRef.current = transcriptMessages(detail);
    setRedact(true);
    setDialogOpen(true);
    prepare(snapshotRef.current, true);
  };
  const downloadJSON = () => {
    setOpen(false);
    onDownloadJSON();
  };
  const closeDialog = () => {
    cancelPending();
    returnFocusRef.current = true;
    setDialogOpen(false);
  };
  const changeRedact = (value: boolean) => {
    setRedact(value);
    prepare(snapshotRef.current, value);
  };
  const downloadMarkdown = () => {
    if (preview.status !== 'ready') return;
    downloadFile(preview.text, TRANSCRIPT_FILENAME, 'text/markdown;charset=utf-8');
    closeDialog();
  };

  return (
    // biome-ignore lint/a11y/noStaticElementInteractions: Child controls own focus; the wrapper handles Escape and focus leaving.
    <div
      ref={wrapperRef}
      role="presentation"
      style={{ position: 'relative', display: 'inline-flex' }}
      onKeyDown={onKeyDown}
      onBlur={(event) => {
        if (open && !event.currentTarget.contains(event.relatedTarget as Node | null) && event.relatedTarget)
          setOpen(false);
      }}
    >
      <button
        ref={triggerRef}
        type="button"
        disabled={!ready}
        aria-expanded={open}
        aria-controls={open ? panelId : undefined}
        onClick={() => setOpen((value) => !value)}
        style={{
          ...buttonStyle,
          cursor: ready ? 'pointer' : 'not-allowed',
          opacity: ready ? 1 : 0.5,
        }}
        onMouseEnter={(event) => {
          if (ready) event.currentTarget.style.background = 'var(--action-hover)';
        }}
        onMouseLeave={(event) => (event.currentTarget.style.background = 'transparent')}
      >
        <Icon name="download" size={12} />
        Export
        <Icon name="chevron" size={11} style={{ transform: open ? 'rotate(180deg)' : undefined }} />
      </button>
      {open && (
        <div id={panelId} className="export-menu">
          <button type="button" className="export-menu-item" onClick={openMarkdown}>
            <Icon name="list" size={12} />
            Markdown transcript…
          </button>
          <button type="button" className="export-menu-item" aria-describedby={jsonNoteId} onClick={downloadJSON}>
            <Icon name="code" size={12} />
            Download JSON
          </button>
          <div id={jsonNoteId} className="export-menu-note">
            The full diagnostic record. It can include tool inputs, tool results and reasoning.
          </div>
        </div>
      )}
      {dialogOpen && (
        <MarkdownExportDialog
          redact={redact}
          onRedactChange={changeRedact}
          preview={preview}
          onDownload={downloadMarkdown}
          onClose={closeDialog}
        />
      )}
    </div>
  );
}

export type PreviewState =
  | { status: 'preparing' }
  | { status: 'ready'; text: string }
  | { status: 'empty' }
  | { status: 'failed'; message: string; retry?: () => void };

interface MarkdownExportDialogProps {
  redact: boolean;
  onRedactChange: (redact: boolean) => void;
  preview: PreviewState;
  onDownload: () => void;
  onClose: () => void;
}

/**
 * The modal source preview. Mounting opens it; every close request goes
 * through onClose so the owner can return focus to its trigger.
 */
export function MarkdownExportDialog({
  redact,
  onRedactChange,
  preview,
  onDownload,
  onClose,
}: MarkdownExportDialogProps) {
  const dialogRef = useRef<HTMLDialogElement>(null);
  const redactRef = useRef<HTMLInputElement>(null);
  const titleId = useId();
  const warningId = useId();
  const statusId = useId();

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    if (!dialog.open) dialog.showModal();
    redactRef.current?.focus();
    return () => {
      if (dialog.open) dialog.close();
    };
  }, []);

  const onKeyDown = (event: ReactKeyboardEvent<HTMLDialogElement>) => {
    // Viewer shortcuts listen on window; none may act behind the dialog.
    event.stopPropagation();
    if (event.key === 'Escape') {
      // Handling Escape here, not through the native cancel event, keeps
      // the close path the same in every browser.
      event.preventDefault();
      onClose();
    }
  };

  let body: ReactNode;
  switch (preview.status) {
    case 'ready':
      body = (
        <textarea
          className="export-dialog-preview"
          aria-label="Markdown preview"
          aria-describedby={warningId}
          readOnly
          spellCheck={false}
          value={preview.text}
        />
      );
      break;
    case 'preparing':
      body = (
        <div className="export-dialog-status" id={statusId} role="status">
          {redact ? 'Redacting the transcript…' : 'Preparing the transcript…'}
        </div>
      );
      break;
    case 'empty':
      body = (
        <div className="export-dialog-status" id={statusId} role="status">
          This session has no prompt or agent reply to export. Download JSON for the full diagnostic record.
        </div>
      );
      break;
    case 'failed':
      body = (
        <div className="export-dialog-status export-dialog-status-error" id={statusId} role="alert">
          <span>{preview.message}</span>
          {preview.retry && (
            <button type="button" className="export-dialog-button" onClick={preview.retry}>
              Try again
            </button>
          )}
        </div>
      );
      break;
  }

  const canDownload = preview.status === 'ready';
  return (
    <dialog
      ref={dialogRef}
      className="export-dialog"
      aria-labelledby={titleId}
      onKeyDown={onKeyDown}
      onCancel={(event) => {
        event.preventDefault();
        onClose();
      }}
    >
      <div className="export-dialog-header">
        <h2 id={titleId} className="export-dialog-title">
          Export Markdown
        </h2>
        <button type="button" className="export-dialog-close" onClick={onClose}>
          <Icon name="close" size={14} />
          Close
        </button>
      </div>
      <div className="export-dialog-body">
        <label className="export-dialog-option">
          <input
            ref={redactRef}
            type="checkbox"
            checked={redact}
            onChange={(event) => onRedactChange(event.currentTarget.checked)}
          />
          Redact known secrets and email addresses
        </label>
        <p id={warningId} className="export-dialog-warning">
          <Icon name="alert" size={13} />
          Review the text for private code, names and paths.
        </p>
        {body}
      </div>
      <div className="export-dialog-footer">
        <button type="button" className="export-dialog-button" onClick={onClose}>
          Cancel
        </button>
        <button
          type="button"
          className="export-dialog-button export-dialog-primary"
          disabled={!canDownload}
          aria-describedby={canDownload ? undefined : statusId}
          onClick={onDownload}
        >
          <Icon name="download" size={12} />
          Download Markdown
        </button>
      </div>
    </dialog>
  );
}

interface CopyMessageProps {
  /** The message's complete source text. */
  text: string;
  /** Accessible name, such as "Copy prompt". */
  label: string;
}

/**
 * Copies one message's original text. Success is shown only after the
 * clipboard write resolves; a refused write shows the text for manual
 * selection instead.
 */
export function CopyMessage({ text, label }: CopyMessageProps) {
  const [feedback, setFeedback] = useState<'copied' | 'manual' | null>(null);
  const seqRef = useRef(0);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const fieldRef = useRef<HTMLTextAreaElement>(null);
  const panelId = useId();
  const messageId = useId();

  // biome-ignore lint/correctness/useExhaustiveDependencies: text is the reset key.
  useEffect(() => {
    seqRef.current++;
    setFeedback(null);
    return () => {
      seqRef.current++;
    };
  }, [text]);

  useEffect(() => {
    if (feedback === 'manual') {
      fieldRef.current?.focus();
      fieldRef.current?.select();
      return;
    }
    if (feedback !== 'copied') return;
    const timer = setTimeout(() => setFeedback(null), 2500);
    return () => clearTimeout(timer);
  }, [feedback]);

  const copy = async () => {
    const seq = ++seqRef.current;
    try {
      // Called before the first await: Firefox and Safari require transient
      // user activation for clipboard writes.
      await navigator.clipboard.writeText(text);
      if (seqRef.current === seq) setFeedback('copied');
    } catch {
      if (seqRef.current === seq) setFeedback('manual');
    }
  };
  const dismiss = () => {
    setFeedback(null);
    triggerRef.current?.focus();
  };
  const onEscape = (event: ReactKeyboardEvent) => {
    if (event.key !== 'Escape' || feedback !== 'manual') return;
    event.preventDefault();
    event.stopPropagation();
    dismiss();
  };

  const message =
    feedback === 'copied' ? 'Copied.' : feedback === 'manual' ? 'Could not copy. Select and copy the text below.' : '';
  return (
    // biome-ignore lint/a11y/noStaticElementInteractions: Child controls own focus; the wrapper handles Escape.
    <div role="presentation" className="message-copy" onKeyDown={onEscape}>
      <div className="message-copy-row">
        <button
          ref={triggerRef}
          type="button"
          className="message-copy-button"
          aria-label={label}
          aria-controls={feedback === 'manual' ? panelId : undefined}
          onClick={copy}
        >
          <Icon name="copy" size={12} />
          Copy
        </button>
        {feedback === 'copied' && (
          <span className="message-copy-done" aria-hidden="true">
            <Icon name="check" size={12} />
            Copied
          </span>
        )}
      </div>
      <div role="status" className="sr-only">
        {message}
      </div>
      {feedback === 'manual' && (
        <section id={panelId} aria-label="Message text" className="message-copy-panel">
          <div id={messageId} aria-hidden="true" className="message-copy-panel-title">
            {message}
          </div>
          <textarea
            ref={fieldRef}
            className="message-copy-field"
            readOnly
            value={text}
            aria-label="Message text"
            aria-describedby={messageId}
            spellCheck={false}
            rows={6}
            onFocus={(event) => event.currentTarget.select()}
          />
          <div className="message-copy-panel-actions">
            <button type="button" className="export-dialog-button" onClick={dismiss}>
              Dismiss
            </button>
          </div>
        </section>
      )}
    </div>
  );
}
