import {
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useRef,
  useState,
  type SubmitEvent,
} from "react";
import { createPortal } from "react-dom";
import {
  Check,
  ChevronRight,
  CircleAlert,
  CopyCheck,
  FileText,
  LoaderCircle,
  UploadCloud,
  X,
} from "lucide-react";
import { addDocument, type DocumentDetail } from "../../api/generated/core.ts";
import { errorMessage } from "./errors";
import FileDrop, { type ReceiveFiles } from "./FileDrop";
import FormDialog from "./FormDialog";
import "./Upload.css";

type TransferState =
  | { state: "queued"; file: File }
  | { state: "sending" }
  | { state: "saved"; doc: DocumentDetail }
  | { state: "error"; error: string; file?: File };

type TransferItem = { key: string; name: string } & TransferState;
type UploadJob = { key: string; file: File };

type UploadsProps = {
  readerId?: number;
  deletedIds: number[];
  showForm: boolean;
  close: () => void;
  onAdded: (doc: DocumentDetail, filename: string) => void;
  onOpen: (doc: DocumentDetail) => boolean;
  onSubmitted: () => void;
};

function validate(file: File) {
  if (!/\.(pdf|jpe?g|png)$/i.test(file.name))
    return "Choose a PDF, JPEG, or PNG file.";
  if (file.size > 32 * 1024 * 1024) return "Choose a file up to 32 MiB.";
  if (!file.size) return "This file is empty.";
  return "";
}

export default function Uploads({
  readerId,
  deletedIds,
  showForm,
  close,
  onAdded,
  onOpen,
  onSubmitted,
}: UploadsProps) {
  const [items, setItems] = useState<TransferItem[]>([]);
  const [host, setHost] = useState<HTMLDialogElement | null>(null);
  const queue = useRef<UploadJob[]>([]);
  const active = useRef(0);

  useEffect(() => {
    // A merge can remove several duplicate-upload shortcuts at once.
    if (readerId || deletedIds.length)
      setItems((list) =>
        list.filter(
          (item) =>
            item.state !== "saved" ||
            (item.doc.id !== readerId && !deletedIds.includes(item.doc.id))
        )
      );
  }, [readerId, deletedIds]);

  // Keep feedback above the dialog where the user dropped their files.
  // React can unmount the dialog directly, without a native close event.
  useLayoutEffect(() => {
    if (host && !host.isConnected) setHost(null);
  });
  useEffect(() => {
    if (!host) return;
    const closed = () => setHost(null);
    host.addEventListener("close", closed);
    return () => host.removeEventListener("close", closed);
  }, [host]);

  function update(key: string, next: TransferState) {
    setItems((list) =>
      list.map((item) =>
        item.key === key ? { key, name: item.name, ...next } : item
      )
    );
  }

  // Limit simultaneous file transfers. Each response publishes its document
  // independently, even if a sibling is still uploading or needs a retry.
  async function sendNext() {
    if (active.current >= 3) return;
    const job = queue.current.shift();
    if (!job) return;
    const { key, file } = job;
    active.current++;
    update(key, { state: "sending" });
    try {
      const doc = await addDocument({ file, "Idempotency-Key": key });
      update(key, { state: "saved", doc });
      onAdded(doc, file.name);
    } catch (err) {
      update(key, {
        state: "error",
        file,
        error:
          err instanceof TypeError
            ? "Couldn’t reach Loom."
            : errorMessage(err, "Upload failed."),
      });
    } finally {
      active.current--;
      sendNext();
    }
  }

  function enqueue(files: File[], dialog: HTMLDialogElement | null = null) {
    setHost(dialog);
    const batch = files.map<TransferItem>((file) => {
      const error = validate(file);
      const key = crypto.randomUUID();
      const name = file.name;
      return error
        ? { key, name, state: "error", error }
        : { key, name, state: "queued", file };
    });
    setItems((list) => [...list, ...batch]);
    for (const item of batch) {
      if (item.state !== "queued") continue;
      queue.current.push(item);
      sendNext();
    }
  }

  function retry(key: string, file: File) {
    update(key, { state: "queued", file });
    queue.current.push({ key, file });
    sendNext();
  }

  function dismiss(key: string) {
    setItems((list) => list.filter((item) => item.key !== key));
  }

  return (
    <>
      {showForm ? (
        <UploadDialog
          close={close}
          onBatch={enqueue}
          onAdded={(doc, filename, key) => {
            close();
            onAdded(doc, filename);
            if (doc.upload_duplicate) {
              setHost(null);
              setItems((list) => [
                ...list,
                { key, name: filename, state: "saved", doc },
              ]);
              return;
            }
            onSubmitted();
            onOpen(doc);
          }}
        />
      ) : (
        <FileDrop onFiles={enqueue} />
      )}
      {!!items.length &&
        createPortal(
          <section
            className="upload-tray"
            aria-label="Uploads"
            aria-live="polite"
          >
            {items.map((item) => (
              <Transfer
                key={item.key}
                {...{ item, retry, onOpen }}
                dismiss={() => dismiss(item.key)}
              />
            ))}
          </section>,
          host || document.body
        )}
    </>
  );
}

type TransferProps = {
  item: TransferItem;
  retry: (key: string, file: File) => void;
  dismiss: () => void;
  onOpen: UploadsProps["onOpen"];
};

function Transfer({ item, retry, dismiss, onOpen }: TransferProps) {
  const { name, state } = item;
  const saved = state === "saved";
  const duplicate = saved && item.doc.upload_duplicate;
  const failed = state === "error";
  const retryFile = failed && item.file;
  const remove = useEffectEvent(dismiss);
  useEffect(() => {
    if (!saved || duplicate) return;
    const timer = setTimeout(remove, 7000);
    return () => clearTimeout(timer);
  }, [saved, duplicate]);

  return (
    <div className={"transfer " + state}>
      {failed ? (
        <CircleAlert />
      ) : duplicate ? (
        <CopyCheck />
      ) : saved ? (
        <Check />
      ) : (
        <LoaderCircle className="spin" />
      )}
      {saved ? (
        <button
          className="transfer-open"
          onClick={() => {
            if (onOpen(item.doc)) dismiss();
          }}
        >
          <span title={name}>
            {name}
            {duplicate && <small>Already in Loom</small>}
          </span>
          Open <ChevronRight />
        </button>
      ) : (
        <div className="transfer-info">
          <span title={name}>{name}</span>
          {failed ? (
            <div role="alert">{item.error}</div>
          ) : state === "queued" ? (
            "Queued"
          ) : (
            "Uploading…"
          )}
        </div>
      )}
      {retryFile && (
        <button onClick={() => retry(item.key, retryFile)}>Retry</button>
      )}
      {(saved || failed) && (
        <button aria-label={"Dismiss " + name} onClick={dismiss}>
          <X />
        </button>
      )}
    </div>
  );
}

type UploadDialogProps = {
  close: () => void;
  onAdded: (doc: DocumentDetail, filename: string, key: string) => void;
  onBatch: ReceiveFiles;
};

function UploadDialog({ close, onAdded, onBatch }: UploadDialogProps) {
  const picker = useRef<HTMLInputElement>(null);
  const attempt = useRef<{ title: string; key: string } | null>(null);
  const [files, setFiles] = useState<File[]>([]);
  const file = files[0];
  const many = files.length > 1;
  const [title, setTitle] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  function choose(selection: File[] | FileList | null) {
    if (!selection?.[0] || busy) return;
    attempt.current = null;
    const problem = selection.length === 1 ? validate(selection[0]) : "";
    setError(problem);
    setFiles(problem ? [] : Array.from(selection));
  }

  async function submit(e: SubmitEvent<HTMLFormElement>) {
    e.preventDefault();
    if (!file || busy) return;
    if (many) {
      close();
      onBatch(files);
      return;
    }
    setBusy(true);
    setError("");
    try {
      // A failed response can arrive after Core has already stored the document.
      const label = title.trim();
      if (attempt.current?.title !== label) {
        attempt.current = { title: label, key: crypto.randomUUID() };
      }
      const added = await addDocument({
        file,
        title: label || undefined,
        "Idempotency-Key": attempt.current.key,
      });
      onAdded(
        added,
        added.upload_duplicate ? file.name : label || file.name,
        attempt.current.key
      );
    } catch (err) {
      setError(errorMessage(err, "Upload failed. Please try again."));
      setBusy(false);
    }
  }

  return (
    <FormDialog
      className="upload-dialog"
      title="Upload document"
      titleId="upload-title"
      closeLabel="Close upload"
      {...{ busy, close, submit }}
    >
      <FileDrop onFiles={busy ? onBatch : choose} selecting={!busy} />
      <input
        type="file"
        ref={picker}
        aria-label="Document file"
        hidden
        multiple
        accept=".pdf,.jpeg,.jpg,.png"
        onChange={(e) => {
          choose(e.target.files);
          e.target.value = "";
        }}
      />
      <button
        className="dropzone"
        type="button"
        disabled={busy}
        onClick={() => picker.current?.click()}
      >
        {file ? <FileText /> : <UploadCloud />}
        <strong>
          {many
            ? files.length + " files"
            : file?.name || "Choose files or drop them here"}
        </strong>
        <span>
          {many
            ? "Titles will be suggested automatically"
            : file
              ? (file.size / 1048576).toFixed(2) + " MB · Choose another file"
              : "PDF, JPEG, or PNG · Up to 32 MiB"}
        </span>
      </button>
      {!many && (
        <>
          <label htmlFor="new-title">
            Title <span>Optional</span>
          </label>
          <input
            id="new-title"
            maxLength={240}
            value={title}
            disabled={busy}
            onChange={(e) => setTitle(e.target.value)}
            placeholder="Suggest a title automatically"
          />
        </>
      )}
      {error && <div role="alert">{error}</div>}
      <div className="dialog-actions">
        <button type="button" disabled={busy} onClick={close}>
          Cancel
        </button>
        <button type="submit" className="primary" disabled={!file || busy}>
          {busy ? (
            <>
              <LoaderCircle className="spin" />
              Uploading…
            </>
          ) : many ? (
            "Upload " + files.length + " files"
          ) : (
            "Upload"
          )}
        </button>
      </div>
    </FormDialog>
  );
}
