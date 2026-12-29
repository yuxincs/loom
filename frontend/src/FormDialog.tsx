import {
  useEffect,
  useRef,
  type ComponentPropsWithoutRef,
  type ReactNode,
  type SubmitEventHandler,
} from "react";
import { X } from "lucide-react";

type Controls = {
  busy: boolean;
  close: () => void;
};

type DialogProps = Controls &
  ComponentPropsWithoutRef<"dialog"> & {
    focusInput?: boolean;
  };

// A picker can open over the reader. Keep its scroll lock in place when
// the nested dialog closes, and suppress dismissal during a pending save.
export function Dialog({ busy, close, focusInput, ...props }: DialogProps) {
  const modal = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const dialog = modal.current;
    if (!dialog) return;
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

type FormDialogProps = Controls & {
  title: string;
  titleId?: string;
  className: string;
  closeLabel?: string;
  submit?: SubmitEventHandler<HTMLFormElement>;
  tools?: ReactNode;
  children: ReactNode;
};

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
}: FormDialogProps) {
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
