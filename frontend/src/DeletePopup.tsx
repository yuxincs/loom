import { useId, useLayoutEffect, useRef, useState } from "react";
import { Trash2 } from "lucide-react";
import { errorMessage } from "./errors";

const supportsPopup = "showPopover" in HTMLElement.prototype;

// Keep the confirmation next to the trash button, including when the
// reader's toolbar wraps. A short window may only have room in the middle.
function place(anchor: HTMLElement, popup: HTMLElement) {
  const box = anchor.getBoundingClientRect();
  const { width, height } = popup.getBoundingClientRect();
  const left = box.left < innerWidth / 2 ? box.left : box.right - width;
  const below = box.bottom + 8;
  const above = box.top - height - 8;
  const fitsBelow = below + height <= innerHeight - 12;
  const top =
    above >= 12 && (box.top > innerHeight / 2 || !fitsBelow)
      ? above
      : fitsBelow
        ? below
        : (innerHeight - height) / 2;
  popup.style.left =
    Math.max(12, Math.min(left, innerWidth - width - 12)) + "px";
  popup.style.top = Math.max(12, top) + "px";
}

type DeletePopupProps = {
  label: string;
  note: string;
  disabled: boolean;
  onDelete: () => Promise<void>;
};

export default function DeletePopup({
  label,
  note,
  disabled,
  onDelete,
}: DeletePopupProps) {
  const id = useId();
  const trigger = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const cancel = useRef<HTMLButtonElement>(null);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useLayoutEffect(() => {
    if (!open) return;
    const popup = panel.current;
    const anchor = trigger.current;
    if (!popup || !anchor) return;
    const update = () => place(anchor, popup);
    update();
    cancel.current?.focus({ preventScroll: true });
    const observer = new ResizeObserver(update);
    observer.observe(popup);
    if (anchor.parentElement) observer.observe(anchor.parentElement);
    window.addEventListener("resize", update);
    window.addEventListener("scroll", update, true);
    return () => {
      observer.disconnect();
      window.removeEventListener("resize", update);
      window.removeEventListener("scroll", update, true);
    };
  }, [open]);

  async function remove() {
    if (busy || disabled) return;
    setBusy(true);
    setError("");
    try {
      await onDelete();
      panel.current?.hidePopover();
    } catch (err) {
      const message = errorMessage(err, "Couldn’t delete. Please try again.");
      if (supportsPopup) {
        setError(message);
        panel.current?.showPopover();
      } else {
        window.alert(message);
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <button
        ref={trigger}
        type="button"
        className="delete-action"
        aria-label={label}
        title={label}
        aria-haspopup="dialog"
        popoverTarget={supportsPopup ? id : undefined}
        disabled={busy || disabled}
        onClick={() => {
          setError("");
          if (!supportsPopup && window.confirm(label + "?\n\n" + note))
            remove();
        }}
      >
        <Trash2 />
      </button>
      {supportsPopup && (
        <div
          id={id}
          ref={panel}
          popover="auto"
          role="dialog"
          className="delete-popup"
          aria-labelledby={id + "-heading"}
          aria-describedby={id + "-note"}
          aria-busy={busy}
          onToggle={(e) => setOpen(e.currentTarget.matches(":popover-open"))}
          onKeyDown={(e) => e.stopPropagation()}
        >
          <h2 id={id + "-heading"}>{label}?</h2>
          <div className="delete-body">
            <div id={id + "-note"}>{note}</div>
            {error && <div role="alert">{error}</div>}
          </div>
          <div className="dialog-actions">
            <button
              ref={cancel}
              type="button"
              popoverTarget={id}
              popoverTargetAction="hide"
              disabled={busy}
            >
              Cancel
            </button>
            <button
              type="button"
              className="delete-confirm"
              disabled={busy || disabled}
              onClick={remove}
            >
              {busy ? "Deleting…" : "Delete"}
            </button>
          </div>
        </div>
      )}
    </>
  );
}
