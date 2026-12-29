import { useEffect, useEffectEvent, useState } from "react";
import { createPortal } from "react-dom";
import { ArrowUp } from "lucide-react";

function hasFiles(transfer: DataTransfer | null): transfer is DataTransfer {
  // Before the drop, browsers expose the kinds but protect the actual files.
  return (
    transfer !== null &&
    (Array.from(transfer.types).includes("Files") || transfer.files.length > 0)
  );
}

function dialogAt(target: EventTarget | null) {
  return target instanceof Element
    ? target.closest<HTMLDialogElement>("dialog[open]")
    : null;
}

export type ReceiveFiles = (
  files: File[],
  dialog?: HTMLDialogElement | null
) => void;

type FileDropProps = { onFiles: ReceiveFiles; selecting?: boolean };

export default function FileDrop({
  onFiles,
  selecting = false,
}: FileDropProps) {
  const [host, setHost] = useState<HTMLElement | null>(null);
  const receive = useEffectEvent(onFiles);
  useEffect(() => {
    let depth = 0;
    function reset() {
      depth = 0;
      setHost(null);
    }
    function over(e: DragEvent) {
      if (!hasFiles(e.dataTransfer)) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = "copy";
      if (e.type === "dragenter") depth++;
      // Native modal dialogs sit above every z-index in the document.
      setHost(dialogAt(e.target) ?? document.body);
    }
    function leave() {
      // Enter fires on the next child before leave fires on the previous
      // child. Keep the same overlay for the whole trip across the window.
      if (--depth <= 0) reset();
    }
    function drop(e: DragEvent) {
      reset();
      if (!hasFiles(e.dataTransfer)) return;
      e.preventDefault();
      const files = Array.from(e.dataTransfer.files);
      if (files.length) receive(files, dialogAt(e.target));
    }
    function cancel(e: KeyboardEvent) {
      if (e.key === "Escape") reset();
    }
    const controller = new AbortController();
    const options = { capture: true, signal: controller.signal };
    window.addEventListener("blur", reset, { signal: controller.signal });
    window.addEventListener("dragenter", over, options);
    window.addEventListener("dragover", over, options);
    window.addEventListener("dragleave", leave, options);
    window.addEventListener("drop", drop, options);
    window.addEventListener("dragend", reset, options);
    window.addEventListener("keydown", cancel, options);
    return () => controller.abort();
  }, []);

  if (!host) return null;
  return createPortal(
    <div className="file-drop" role="status">
      <div className="drop-prompt">
        <div className="drop-papers" aria-hidden="true">
          <ArrowUp />
        </div>
        <b>{selecting ? "Drop to select" : "Drop to upload"}</b>
        <div>PDF, JPEG or PNG · Up to 32 MiB each</div>
      </div>
    </div>,
    host
  );
}
