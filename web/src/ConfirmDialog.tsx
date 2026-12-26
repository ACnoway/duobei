import React, { useEffect, useRef } from 'react';

export interface ConfirmOptions {
  title: string;
  body: React.ReactNode;
  confirmLabel?: string;
  cancelLabel?: string;
  tone?: 'primary' | 'danger';
}

export default function ConfirmDialog({
  title,
  body,
  confirmLabel = '确认',
  cancelLabel = '取消',
  tone = 'primary',
  onConfirm,
  onCancel,
}: ConfirmOptions & {
  onConfirm: () => void;
  onCancel: () => void;
}) {
  const dialog = useRef<HTMLDialogElement>(null);
  const cancelBtn = useRef<HTMLButtonElement>(null);
  const confirmBtn = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    const el = dialog.current;
    if (!el) return;
    el.showModal();
    if (tone === 'danger') cancelBtn.current?.focus();
    else confirmBtn.current?.focus();
  }, [tone]);

  return (
    <dialog
      ref={dialog}
      className="confirm-dialog"
      aria-labelledby="confirm-dialog-title"
      onCancel={e => {
        e.stopPropagation();
        e.preventDefault();
        onCancel();
      }}
      onClose={e => {
        e.stopPropagation();
      }}
      onClick={e => {
        if (e.target === e.currentTarget) onCancel();
      }}
    >
      <div className="dialog-head">
        <h2 id="confirm-dialog-title" tabIndex={-1}>{title}</h2>
        <button type="button" className="btn secondary sm" onClick={onCancel}>关闭</button>
      </div>
      <div className="dialog-body confirm-body">{body}</div>
      <div className="dialog-foot end">
        <button type="button" ref={cancelBtn} className="btn secondary" onClick={onCancel}>{cancelLabel}</button>
        <button
          type="button"
          ref={confirmBtn}
          className={`btn ${tone === 'danger' ? 'danger' : ''}`.trim()}
          onClick={onConfirm}
        >
          {confirmLabel}
        </button>
      </div>
    </dialog>
  );
}
