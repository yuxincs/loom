import React, { useState } from "react";
import { useMutation, useQuery } from "@tanstack/react-query";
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

function WorkflowEditor({ item, targets, busy, error, save, remove, close }) {
  const [name, setName] = useState(item.name ?? "");
  const [target, setTarget] = useState(item.action?.target ?? targets[0]);
  const [enabled, setEnabled] = useState(item.enabled ?? true);
  const missing = !targets.includes(target);
  const replacing =
    item.id && (target !== item.action.target || !item.available);

  function submit(event) {
    event.preventDefault();
    if (busy || !name.trim() || missing) return;
    save({
      name: name.trim(),
      trigger: "document.uploaded",
      action: { type: "webhook", target },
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
        disabled={busy}
        value={name}
        onChange={(e) => setName(e.target.value)}
      />
      <div className="workflow-trigger">
        Document uploaded <ArrowRight aria-hidden /> Send webhook
      </div>
      <label htmlFor="workflow-target">Destination</label>
      <select
        id="workflow-target"
        value={target}
        disabled={busy}
        onChange={(e) => setTarget(e.target.value)}
      >
        {missing && (
          <option disabled value={target}>
            {target} (unavailable)
          </option>
        )}
        {targets.map((alias) => (
          <option key={alias} value={alias}>
            {alias}
          </option>
        ))}
      </select>
      {missing ? (
        <div role="status">
          Choose a configured destination to save this workflow.
        </div>
      ) : replacing ? (
        <div role="status" className="workflow-warning">
          Saving connects to the new destination and discards pending and failed
          deliveries.
        </div>
      ) : null}
      <Enabled
        label="Enable workflow"
        enabled={enabled}
        disabled={busy}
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
        <button className="primary" disabled={busy || !name.trim() || missing}>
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
  const change = useMutation({
    mutationFn: (action) => action(),
    onSuccess: async () => {
      await query.refetch();
      edit(null);
    },
  });
  const busy = change.isPending;
  const { workflows = [], webhook_targets: targets = [] } = query.data ?? {};
  const choices = targets.filter(
    (target) =>
      !workflows.some((w) => w.action.target === target && w.id !== editor?.id)
  );

  function showEditor(item) {
    change.reset();
    edit(item);
  }

  if (editor) {
    return (
      <WorkflowEditor
        item={editor}
        targets={choices}
        busy={busy}
        error={change.error}
        close={() => showEditor(null)}
        save={(params) =>
          change.mutate(() =>
            editor.id
              ? updateWorkflow({ id: editor.id, ...params })
              : createWorkflow(params)
          )
        }
        remove={() =>
          change.mutateAsync(() => deleteWorkflow({ id: editor.id }))
        }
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
      {change.error && <div role="alert">{change.error.message}</div>}
      {query.data && !workflows.length && (
        <div className="workflow-empty">
          <Webhook aria-hidden /> Send a webhook when a document is uploaded.
        </div>
      )}
      {query.data && !targets.length && (
        <div role="status">
          Set <code>LOOM_WEBHOOKS</code> on the server to add destinations.
        </div>
      )}
      {workflows.length > 0 && (
        <ul className="workflow-list">
          {workflows.map((item) => (
            <li key={item.id}>
              <div className="workflow-rule">
                <div>
                  <strong>{item.name}</strong>
                  <span>On upload → {item.action.target}</span>
                </div>
                <Enabled
                  label={`Enable ${item.name}`}
                  enabled={item.enabled}
                  disabled={busy || !item.available}
                  toggle={() =>
                    change.mutate(() =>
                      updateWorkflow({ ...item, enabled: !item.enabled })
                    )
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
                retry={() =>
                  change.mutate(() => retryWorkflow({ id: item.id }))
                }
              />
            </li>
          ))}
        </ul>
      )}
      {choices.length > 0 && (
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
