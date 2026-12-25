import React, { useState } from "react";
import { AlertCircle, FileText, LoaderCircle } from "lucide-react";
import { getThumbnailUrl } from "../../api/generated/core.js";
import ThumbnailImage from "./ThumbnailImage.jsx";
import { activity } from "./processing.js";

export const date = (iso) =>
  iso
    ? new Date(iso.slice(0, 10) + "T12:00:00").toLocaleDateString("en-US", {
        month: "short",
        day: "numeric",
        year: "numeric",
      })
    : "Undated";
export const format = (d) => (d.mime?.split("/")[1] || "File").toUpperCase();
export const preview = (d) =>
  d.original && ["PDF", "JPEG", "PNG"].includes(format(d));

export function Status({ doc }) {
  const label = activity(doc);
  if (label)
    return (
      <span className="status" role="status">
        <LoaderCircle className="spin" aria-hidden />
        {label}
      </span>
    );
  if (doc.status === "failed" || doc.reprocess_failed)
    return (
      <span className="status failed" role="status">
        <AlertCircle />
        {doc.reprocess_failed ? "Reprocessing failed" : "Processing failed"}
      </span>
    );
  return null;
}

export function Btn({ label, ...props }) {
  return <button title={label} aria-label={label} {...props} />;
}

export function Sheet({ d, big = false, original }) {
  const [bad, fail] = useState(false);
  return bad || !preview(d) ? (
    <div className="empty">
      <FileText />
      {big ? "Page unavailable" : format(d)}
    </div>
  ) : !big ? (
    <ThumbnailImage
      id={d.id}
      page={1}
      width={440}
      revision={d.revision}
      onError={() => fail(true)}
    />
  ) : (
    <img
      loading="eager"
      src={getThumbnailUrl({
        id: d.id,
        page: 1,
        width: 1500,
        revision: d.revision,
        original,
      })}
      alt={d.title}
      onError={() => fail(true)}
    />
  );
}
