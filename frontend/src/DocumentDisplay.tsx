import { useState, type ComponentProps } from "react";
import { AlertCircle, FileText, LoaderCircle } from "lucide-react";
import {
  getThumbnailUrl,
  type Document as LoomDocument,
} from "../../api/generated/core.ts";
import ThumbnailImage from "./ThumbnailImage";
import { activity } from "./processing";

export const date = (iso: string) =>
  iso
    ? new Date(iso.slice(0, 10) + "T12:00:00").toLocaleDateString("en-US", {
        month: "short",
        day: "numeric",
        year: "numeric",
      })
    : "Undated";
export const format = (d: LoomDocument) =>
  (d.mime?.split("/")[1] || "File").toUpperCase();
export const preview = (d: LoomDocument) =>
  d.original && ["PDF", "JPEG", "PNG"].includes(format(d));

export function Status({ doc }: { doc: LoomDocument }) {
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

export function Btn({
  label,
  ...props
}: ComponentProps<"button"> & { label: string }) {
  return <button title={label} aria-label={label} {...props} />;
}

type SheetProps = { d: LoomDocument; big?: boolean; original?: boolean };

export function Sheet({ d, big = false, original }: SheetProps) {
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
