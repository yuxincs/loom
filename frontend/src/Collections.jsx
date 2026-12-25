import React, { useEffect, useRef, useState } from "react";
import DeletePopup from "./DeletePopup.jsx";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Check,
  Folder,
  FolderInput,
  FolderSearch,
  LoaderCircle,
  Plus,
  X,
} from "lucide-react";
import {
  addCollectionDocument,
  createCollection,
  deleteCollection,
  listCollections,
  removeCollectionDocument,
  updateCollection,
} from "../../api/generated/core.js";

export function useCollections() {
  const client = useQueryClient();
  const query = useQuery({
    queryKey: ["collections"],
    queryFn: ({ signal }) => listCollections({}, { signal }),
    refetchOnWindowFocus: true,
    refetchInterval: ({ state }) =>
      state.data?.collections.some((item) => item.pending) ? 2000 : false,
  });

  // A match can finish before the next refresh. Watch the counts as well
  // as the queue, including the last decision in a batch.
  const previous = useRef();
  useEffect(() => {
    if (!query.data) return;
    const next = new Map(query.data.collections.map((item) => [item.id, item]));
    if (previous.current) {
      let changed = false;
      for (const [id, old] of previous.current) {
        const item = next.get(id);
        if (!item) {
          changed = true;
        } else if (old.count !== item.count || (old.pending && !item.pending)) {
          changed = true;
          client.invalidateQueries({
            queryKey: ["documents", { collection: id }],
          });
        }
      }
      if (changed)
        client.invalidateQueries(
          { queryKey: ["document"] },
          { cancelRefetch: false }
        );
    }
    previous.current = next;
  }, [client, query.data]);
  return query;
}

function CollectionIcon({ item }) {
  if (item.pending) return <LoaderCircle className="spin" />;
  return item.description ? <FolderSearch /> : <Folder />;
}

export function CollectionNav({ query, selected, select, create }) {
  const items = query.data?.collections ?? [];
  return (
    <>
      <div className="collections-heading">
        <h3>Collections</h3>
        {items.length > 0 && (
          <button
            title="New collection"
            aria-label="New collection"
            aria-haspopup="dialog"
            onClick={create}
          >
            <Plus />
          </button>
        )}
      </div>
      {query.error && (
        <button onClick={() => query.refetch()}>
          Retry loading collections
        </button>
      )}
      {!items.length && !query.isPending && !query.error && (
        <button onClick={create} aria-haspopup="dialog">
          <Plus /> New collection
        </button>
      )}
      {items.map((item) => (
        <button
          key={item.id}
          className={item.id === selected ? "selected" : ""}
          aria-current={item.id === selected ? "page" : undefined}
          title={item.description || item.name}
          aria-description={
            item.pending ? "Matching documents" : item.description || undefined
          }
          onClick={() => select(item.id)}
        >
          <CollectionIcon item={item} />
          <b>{item.name}</b>
          <span>{item.count}</span>
        </button>
      ))}
    </>
  );
}

function CollectionDialog({ title, busy, close, submit, children }) {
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
      className="form-dialog collection-dialog"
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

export function CollectionEditor({
  item,
  close,
  onSaved,
  addDocument = false,
}) {
  const client = useQueryClient();
  const [name, setName] = useState(item?.name ?? "");
  const [description, setDescription] = useState(item?.description ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  async function save(deleting = false) {
    if (busy || (!deleting && !name.trim())) return;
    setBusy(true);
    setError("");
    try {
      const params = {
        name: name.trim(),
        description: description.trim() || null,
      };
      let saved;
      if (deleting) await deleteCollection({ id: item.id });
      else if (item) saved = await updateCollection({ id: item.id, ...params });
      else saved = await createCollection(params);
      await client.invalidateQueries({ queryKey: ["collections"] });
      onSaved(saved);
    } catch (err) {
      setBusy(false);
      if (deleting) throw err;
      setError(err.message);
    }
  }

  function submit(event) {
    event.preventDefault();
    save();
  }

  const title = item ? "Edit collection" : "New collection";
  return (
    <CollectionDialog {...{ title, busy, close, submit }}>
      <label htmlFor="collection-name">Name</label>
      <input
        id="collection-name"
        required
        maxLength={100}
        value={name}
        disabled={busy}
        onChange={(e) => setName(e.target.value)}
      />
      <label htmlFor="collection-description">
        Description <span>Optional</span>
      </label>
      <textarea
        id="collection-description"
        aria-describedby="collection-hint"
        rows={3}
        maxLength={1500}
        value={description}
        disabled={busy}
        placeholder="Electricity bills for my apartment"
        onChange={(e) => setDescription(e.target.value)}
      />
      <div id="collection-hint">
        {item?.description && !description.trim()
          ? "Removing the description stops automatic matching and keeps current documents."
          : "Describe which documents Loom should add automatically from your library and future uploads."}
      </div>
      {error && <div role="alert">{error}</div>}
      <div className="dialog-actions">
        {item && (
          <DeletePopup
            label="Delete collection"
            note={`Delete “${item.name}”? All documents will stay in your library.`}
            disabled={busy}
            onDelete={() => save(true)}
          />
        )}
        <button type="button" onClick={close} disabled={busy}>
          Cancel
        </button>
        <button
          type="submit"
          disabled={busy || !name.trim()}
          className="primary"
        >
          {busy && <LoaderCircle className="spin" />}
          {item ? "Save" : addDocument ? "Create and add" : "Create"}
        </button>
      </div>
    </CollectionDialog>
  );
}

export function CollectionPicker({ doc, query }) {
  const client = useQueryClient();
  const [mode, setMode] = useState(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const close = () => setMode(null);

  async function toggle(id, remove = false) {
    setBusy(true);
    setError("");
    try {
      const update = remove ? removeCollectionDocument : addCollectionDocument;
      await update({ id, documentId: doc.id });
      await Promise.all([
        client.invalidateQueries({ queryKey: ["document", doc.id] }),
        client.invalidateQueries({ queryKey: ["collections"] }),
      ]);
    } catch (err) {
      setError(err.message);
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <button
        aria-label="Manage collections"
        title="Manage collections"
        aria-haspopup="dialog"
        onClick={() => {
          setError("");
          setMode("choose");
        }}
      >
        <FolderInput />
      </button>
      {mode === "create" && (
        <CollectionEditor
          addDocument
          close={() => setMode("choose")}
          onSaved={(item) => {
            setMode("choose");
            toggle(item.id);
          }}
        />
      )}
      {mode === "choose" && (
        <CollectionDialog title="Collections" {...{ close, busy }}>
          {query.error && (
            <button type="button" onClick={() => query.refetch()}>
              Retry loading collections
            </button>
          )}
          {query.isPending && <div role="status">Loading collections…</div>}
          {query.data?.collections.length > 0 && (
            <div className="collection-choices">
              {query.data.collections.map((item) => {
                const checked = doc.collection_ids.includes(item.id);
                return (
                  <button
                    type="button"
                    key={item.id}
                    role="checkbox"
                    aria-checked={checked}
                    title={item.description || item.name}
                    disabled={busy}
                    onClick={() => toggle(item.id, checked)}
                  >
                    <CollectionIcon item={item} />
                    {item.name}
                    {checked && <Check />}
                  </button>
                );
              })}
            </div>
          )}
          {error && <div role="alert">{error}</div>}
          <div className="dialog-actions">
            <button
              className="new-collection"
              type="button"
              disabled={busy}
              onClick={() => setMode("create")}
            >
              <Plus /> New collection
            </button>
            <button
              type="button"
              disabled={busy}
              className="primary"
              onClick={close}
            >
              Done
            </button>
          </div>
        </CollectionDialog>
      )}
    </>
  );
}
