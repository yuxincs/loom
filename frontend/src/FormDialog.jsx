import React, { useEffect, useRef } from "react";
import { X } from "lucide-react";

// A picker can open over the reader. Keep its scroll lock in place when
// the nested dialog closes, and suppress dismissal during a pending save.
export function Dialog({ busy, close, focusInput, ...props }) {
  const modal = useRef(null);
  useEffect(() => {
    const dialog = modal.current;
    const overflow = document.body.style.overflow;
    dialog.showModal();
    if (focusInput) dialog.querySelector("input")?.focus();
    document.body.style.overflow = "hidden";
    return () => {
      dialog.close();
      document.body.style.overflow = overflow;
    };
  }, []);
  return (
    <dialog
      {...props}
      ref={modal}
      onKeyDown={(e) => e.stopPropagation()}
      onCancel={(e) => {
        e.preventDefault();
        e.stopPropagation();
        if (!busy) close();
      }}
      onClick={(e) => {
        if (!busy && e.target === e.currentTarget) close();
      }}
    />
  );
}

export default function FormDialog({
  title,
  titleId,
  className,
  busy,
  close,
  closeLabel = "Close",
  submit,
  tools,
  children,
}) {
  return (
    <Dialog
      className={`form-dialog ${className}`}
      aria-label={titleId ? undefined : title}
      aria-labelledby={titleId}
      {...{ busy, close }}
      focusInput
    >
      <form onSubmit={submit}>
        <header>
          <h2 id={titleId}>{title}</h2>
          {tools}
          <button
            type="button"
            disabled={busy}
            aria-label={closeLabel}
            onClick={close}
          >
            <X />
          </button>
        </header>
        {children}
      </form>
    </Dialog>
  );
}
