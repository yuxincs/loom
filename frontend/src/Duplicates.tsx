import { useEffect, useRef, useState } from "react";
import { useVirtualizer } from "@tanstack/react-virtual";
import { ChevronRight, Copy, LoaderCircle, X } from "lucide-react";
import type {
  DocumentDetail,
  DuplicateMatch,
} from "../../api/generated/core.ts";
import { date } from "./DocumentDisplay";
import { errorMessage } from "./errors";

export function DuplicateCount({ count }: { count?: number }) {
  if (!count) return null;
  const label =
    count === 1 ? "1 duplicate match" : count + " duplicate matches";
  return (
    <span
      className="duplicate-count"
      role="img"
      aria-label={label}
      title={label}
    >
      <Copy /> {count}
    </span>
  );
}

type MatchActions = {
  load: (id: number) => DocumentDetail | Promise<DocumentDetail>;
  onOpen: (doc: DocumentDetail) => void;
  refresh: () => void;
};

export function DuplicateMatches({
  matches = [],
  disabled,
  ...props
}: MatchActions & { matches?: DuplicateMatch[]; disabled: boolean }) {
  const [show, setShow] = useState(false);
  return (
    <>
      {!!matches.length && (
        <button
          className="duplicate-link"
          aria-label="View duplicates"
          aria-haspopup="dialog"
          title={
            disabled
              ? "Save or cancel edits to view duplicates"
              : "View duplicates"
          }
          disabled={disabled}
          onClick={() => setShow(true)}
        >
          <DuplicateCount count={matches.length} />
        </button>
      )}
      {show && (
        <MatchDialog
          matches={matches}
          close={() => setShow(false)}
          {...props}
        />
      )}
    </>
  );
}

function MatchDialog({
  matches,
  close,
  load,
  onOpen,
  refresh,
}: MatchActions & { matches: DuplicateMatch[]; close: () => void }) {
  const dialog = useRef<HTMLDialogElement>(null);
  const scroll = useRef<HTMLDivElement>(null);
  const [loading, setLoading] = useState<number | null>(null);
  const [error, setError] = useState("");
  const rows = useVirtualizer({
    count: matches.length,
    getScrollElement: () => scroll.current,
    estimateSize: () => 64,
    overscan: 3,
  });

  useEffect(() => {
    const modal = dialog.current;
    if (!modal) return;
    modal.showModal();
    return () => modal.close();
  }, []);

  async function choose(id: number) {
    setLoading(id);
    setError("");
    try {
      // Keep the current reader intact if the match was removed or the
      // user closed the picker while its details were loading.
      const doc = await load(id);
      if (dialog.current?.open) onOpen(doc);
    } catch (err) {
      if (!dialog.current?.open) return;
      setError(errorMessage(err, "Couldn’t open this document."));
      setLoading(null);
      refresh();
    }
  }

  return (
    <dialog
      className="form-dialog duplicate-dialog"
      ref={dialog}
      aria-labelledby="duplicates-title"
      onCancel={(event) => {
        event.stopPropagation();
        close();
      }}
      onClick={(event) => {
        if (event.target === dialog.current) close();
      }}
    >
      <div>
        <header>
          <h2 id="duplicates-title">Duplicates</h2>
          <button aria-label="Close duplicates" onClick={close}>
            <X />
          </button>
        </header>
        {error && <div role="alert">{error}</div>}
        {!matches.length && <p>No duplicates found.</p>}
        <div className="duplicate-options" ref={scroll}>
          <ul style={{ height: rows.getTotalSize() }}>
            {rows.getVirtualItems().map(({ index, start, size }) => {
              const item = matches[index];
              if (!item) return null;
              return (
                <li
                  key={item.id}
                  aria-posinset={index + 1}
                  aria-setsize={matches.length}
                  style={{ top: start, height: size }}
                >
                  <button
                    disabled={loading != null}
                    onClick={() => choose(item.id)}
                  >
                    <span>
                      <b title={item.title}>{item.title}</b>
                      {item.kind === "file"
                        ? "Identical file"
                        : "Matching OCR text"}{" "}
                      · {date(item.date)}
                    </span>
                    {loading === item.id ? (
                      <LoaderCircle className="spin" />
                    ) : (
                      <ChevronRight />
                    )}
                  </button>
                </li>
              );
            })}
          </ul>
        </div>
      </div>
    </dialog>
  );
}
