import React, { useEffect, useRef } from "react";
import { X } from "lucide-react";

export default function FormDialog({
  title,
  className,
  busy,
  close,
  submit,
  tools,
  children,
}) {
  const modal = useRef(null);
  useEffect(() => {
    const dialog = modal.current;
    dialog.showModal();
    dialog.querySelector("input")?.focus();
    const overflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    return () => {
      dialog.close();
      document.body.style.overflow = overflow;
    };
  }, []);
  return (
    <dialog
      className={`form-dialog ${className}`}
      aria-label={title}
      ref={modal}
      onKeyDown={(e) => e.stopPropagation()}
      onCancel={(e) => {
        e.preventDefault();
        e.stopPropagation();
        if (!busy) close();
      }}
      onClick={(e) => {
        if (!busy && e.target === modal.current) close();
      }}
    >
      <form onSubmit={submit}>
        <header>
          <h2>{title}</h2>
          {tools}
          <button
            type="button"
            disabled={busy}
            aria-label="Close"
            onClick={close}
          >
            <X />
          </button>
        </header>
        {children}
      </form>
    </dialog>
  );
}
