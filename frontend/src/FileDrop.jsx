import React, { useEffect, useEffectEvent, useState } from "react";
import { createPortal } from "react-dom";
import { ArrowUp } from "lucide-react";

function hasFiles(transfer) {
  // Before the drop, browsers expose the kinds but protect the actual files.
  return (
    transfer &&
    (Array.from(transfer.types).includes("Files") || transfer.files.length > 0)
  );
}

export default function FileDrop({ onFiles, selecting = false }) {
  const [host, setHost] = useState(null);
  const receive = useEffectEvent(onFiles);
  useEffect(() => {
    let depth = 0;
    function reset() {
      depth = 0;
      setHost(null);
    }
    function over(e) {
      if (!hasFiles(e.dataTransfer)) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = "copy";
      if (e.type === "dragenter") depth++;
      // Native modal dialogs sit above every z-index in the document.
      setHost(e.target.closest?.("dialog[open]") || document.body);
    }
    function leave() {
      // Enter fires on the next child before leave fires on the previous
      // child. Keep the same overlay for the whole trip across the window.
      if (--depth <= 0) reset();
    }
    function drop(e) {
      reset();
      if (!hasFiles(e.dataTransfer)) return;
      e.preventDefault();
      const files = Array.from(e.dataTransfer.files);
      if (files.length) receive(files, e.target.closest?.("dialog[open]"));
    }
    function cancel(e) {
      if (e.key === "Escape") reset();
    }
    const events = {
      dragenter: over,
      dragover: over,
      dragleave: leave,
      drop,
      dragend: reset,
      keydown: cancel,
    };
    window.addEventListener("blur", reset);
    for (const [type, listener] of Object.entries(events))
      window.addEventListener(type, listener, true);
    return () => {
      window.removeEventListener("blur", reset);
      for (const [type, listener] of Object.entries(events))
        window.removeEventListener(type, listener, true);
    };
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
