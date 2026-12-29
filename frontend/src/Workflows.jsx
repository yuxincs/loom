import React, { useRef, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, Pencil, Plus, RefreshCw, Webhook } from "lucide-react";
import { Btn } from "./DocumentDisplay.jsx";
import DeletePopup from "./DeletePopup.jsx";
import FormDialog from "./FormDialog.jsx";
import {
  createWorkflow,
  deleteWorkflow,
  listWorkflows,
  retryWorkflow,
  updateWorkflow,
} from "../../api/generated/core.js";
import "./Workflows.css";

function Enabled({ label, enabled, disabled, toggle }) {
  return (
    <button
      type="button"
      className="workflow-toggle"
      role="switch"
      aria-label={label}
      aria-checked={enabled}
      disabled={disabled}
      onClick={toggle}
    >
      {enabled ? "Enabled" : "Paused"}
    </button>
  );
}

function WorkflowEditor({ item, busy, error, save, remove, close }) {
  const [name, setName] = useState(item.name ?? "");
  const saved = item.available && item.webhook;
  const locked = item.webhook && !item.available;
  const [replacing, setReplacing] = useState(false);
  const [hasURL, setHasURL] = useState(false);
  const [removeSigning, setRemoveSigning] = useState(false);
  const url = useRef(null);
  const secret = useRef(null);
  const [enabled, setEnabled] = useState(item.enabled ?? true);
  const keeping = saved && !replacing;
  const signed = keeping && saved.signed;
  const canSave = !busy && !locked && name.trim() && (keeping || hasURL);

  function toggleURL() {
    setReplacing(!replacing);
    setHasURL(false);
    setRemoveSigning(false);
  }

  function submit(event) {
    event.preventDefault();
    if (!canSave) return;
    const action = { type: "webhook" };
    if (keeping) action.target = item.action.target;
    else action.url = url.current.value.trim();
    if (removeSigning) action.secret = "";
    else if (secret.current?.value) action.secret = secret.current.value;
    save({
      name: name.trim(),
      trigger: "document.uploaded",
      action,
      enabled,
    });
  }

  return (
    <FormDialog
      className="workflow-dialog"
      title={item.id ? "Edit workflow" : "New workflow"}
      {...{ busy, close, submit }}
    >
      <label htmlFor="workflow-name">Name</label>
      <input
        id="workflow-name"
        maxLength={100}
        required
        disabled={busy || !!locked}
        value={name}
        onChange={(e) => setName(e.target.value)}
      />
      <div className="workflow-trigger">
        Document uploaded <ArrowRight aria-hidden /> Send webhook
      </div>
      {locked ? (
        <div role="status" className="workflow-warning">
          Restore the library’s webhook.key and restart Loom to recover this
          destination.
        </div>
      ) : (
        <>
          <div className="workflow-field">
            {keeping ? (
              <div className="workflow-host">{saved.host}</div>
            ) : (
              <label htmlFor="workflow-url">Webhook URL</label>
            )}
            {saved && (
              <button type="button" disabled={busy} onClick={toggleURL}>
                {replacing ? "Keep saved URL" : "Replace URL"}
              </button>
            )}
          </div>
          {!keeping && (
            <input
              id="workflow-url"
              type="url"
              ref={url}
              required
              disabled={busy}
              placeholder="https://hooks.example.org/loom"
              autoComplete="off"
              autoCapitalize="none"
              spellCheck={false}
              onChange={(e) => setHasURL(!!e.target.value.trim())}
            />
          )}
          <div className="workflow-field">
            {removeSigning ? (
              <span role="status">Signing will be removed.</span>
            ) : (
              <label htmlFor="workflow-secret">Signing secret</label>
            )}
            {signed && (
              <button
                type="button"
                disabled={busy}
                onClick={() => setRemoveSigning(!removeSigning)}
              >
                {removeSigning ? "Undo" : "Remove signing"}
              </button>
            )}
          </div>
          {!removeSigning && (
            <input
              key={replacing}
              id="workflow-secret"
              type="password"
              ref={secret}
              disabled={busy}
              placeholder={
                signed ? "Leave blank to keep the current key" : "Optional"
              }
              autoComplete="new-password"
            />
          )}
        </>
      )}
      {item.id && !item.webhook ? (
        <div role="status">
          Re-enter the original URL and optional signing secret to reconnect.
          A different URL discards pending and failed deliveries.
        </div>
      ) : replacing ? (
        <div role="status" className="workflow-warning">
          A different URL discards pending and failed deliveries.
          {saved.signed && " Enter a new secret to keep signing."}
        </div>
      ) : null}
      <Enabled
        label="Enable workflow"
        enabled={enabled}
        disabled={busy || !!locked}
        toggle={() => setEnabled(!enabled)}
      />
      {!enabled && (
        <div role="status">
          Pausing holds pending deliveries and skips new uploads.
        </div>
      )}
      {error && <div role="alert">{error.message}</div>}
      <div className="dialog-actions">
        {item.id && (
          <DeletePopup
            label="Delete workflow"
            note={`Delete “${item.name}” and discard its pending and failed deliveries?`}
            onDelete={remove}
            disabled={busy}
          />
        )}
        <button type="button" onClick={close} disabled={busy}>
          Cancel
        </button>
        <button className="primary" disabled={!canSave}>
          {item.id ? "Save" : "Create"}
        </button>
      </div>
    </FormDialog>
  );
}

function DeliveryStatus({ item, retry, busy }) {
  const { available, enabled, pending, failed, last_delivered_at: last } = item;
  return (
    <div className="workflow-status">
      {!available && (
        <span className="workflow-warning">Destination unavailable</span>
      )}
      {pending > 0 && <span>{pending} pending</span>}
      {failed > 0 && <span className="workflow-warning">{failed} failed</span>}
      {failed > 0 && available && enabled && (
        <button
          type="button"
          disabled={busy}
          aria-label={`Retry failed deliveries for ${item.name}`}
          onClick={retry}
        >
          Retry failed
        </button>
      )}
      {last && (
        <time dateTime={last}>
          Last sent{" "}
          {new Date(last).toLocaleString(undefined, {
            dateStyle: "medium",
            timeStyle: "short",
          })}
        </time>
      )}
    </div>
  );
}

export default function Workflows({ close }) {
  const [editor, edit] = useState(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState(null);
  const query = useQuery({
    queryKey: ["workflows"],
    queryFn: ({ signal }) => listWorkflows({}, { signal }),
    gcTime: 0,
    refetchOnWindowFocus: !editor,
    refetchInterval: ({ state }) =>
      !editor &&
      state.data?.workflows.some((w) => w.pending && w.available && w.enabled)
        ? 2000
        : false,
  });
  const { workflows = [] } = query.data ?? {};

  // Keep URLs and signing keys out of the mutation cache.
  async function change(request) {
    setBusy(true);
    setError(null);
    try {
      await request;
      await query.refetch();
      edit(null);
    } finally {
      setBusy(false);
    }
  }

  function submit(request) {
    change(request).catch(setError);
  }

  function showEditor(item) {
    setError(null);
    edit(item);
  }

  if (editor) {
    return (
      <WorkflowEditor
        item={editor}
        busy={busy}
        error={error}
        close={() => showEditor(null)}
        save={(params) =>
          submit(
            editor.id
              ? updateWorkflow({ id: editor.id, ...params })
              : createWorkflow(params)
          )
        }
        remove={() => change(deleteWorkflow({ id: editor.id }))}
      />
    );
  }
  return (
    <FormDialog
      className="workflow-dialog"
      title="Workflows"
      close={close}
      busy={busy}
      tools={
        <Btn
          type="button"
          label="Refresh workflows"
          disabled={busy || query.isFetching}
          onClick={() => query.refetch()}
        >
          <RefreshCw className={query.isFetching ? "spin" : ""} />
        </Btn>
      }
    >
      {query.isPending && <div role="status">Loading workflows…</div>}
      {query.error && (
        <div role="alert">Couldn’t load workflows. Try refreshing.</div>
      )}
      {error && <div role="alert">{error.message}</div>}
      {query.data && !workflows.length && (
        <div className="workflow-empty">
          <Webhook aria-hidden /> Send a webhook when a document is uploaded.
        </div>
      )}
      {workflows.length > 0 && (
        <ul className="workflow-list">
          {workflows.map((item) => (
            <li key={item.id}>
              <div className="workflow-rule">
                <div>
                  <strong>{item.name}</strong>
                  <span>
                    On upload → {item.webhook?.host || "Webhook"}
                    {item.webhook?.signed && " · Signed"}
                  </span>
                </div>
                <Enabled
                  label={`Enable ${item.name}`}
                  enabled={item.enabled}
                  disabled={busy || !item.available}
                  toggle={() =>
                    submit(updateWorkflow({ ...item, enabled: !item.enabled }))
                  }
                />
                <Btn
                  type="button"
                  label={`Edit ${item.name}`}
                  disabled={busy}
                  onClick={() => showEditor(item)}
                >
                  <Pencil />
                </Btn>
              </div>
              <DeliveryStatus
                item={item}
                busy={busy}
                retry={() => submit(retryWorkflow({ id: item.id }))}
              />
            </li>
          ))}
        </ul>
      )}
      {query.data && (
        <button
          className="primary"
          type="button"
          disabled={busy}
          onClick={() => showEditor({})}
        >
          <Plus /> New workflow
        </button>
      )}
    </FormDialog>
  );
}
