import { useState, type DragEvent } from "react";

// Page and merge drags share the insertion rule, but each accepts only its
// own transfer type. Never intercept files dropped for upload.
export default function useDragOrder(
  type: string,
  move: (from: number, to: number) => void
) {
  const [drag, setDrag] = useState<{ from: number; to: number } | null>(null);
  const end = () => setDrag(null);

  function target(event: DragEvent, to: number) {
    if (!drag || !Array.from(event.dataTransfer.types).includes(type)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "move";
    if (event.type === "drop") {
      end();
      move(drag.from, to);
    } else if (drag.to !== to) setDrag({ ...drag, to });
  }

  function row(index: number, value: number | null) {
    const over = (event: DragEvent) => target(event, index);
    const inserting = drag?.to === index && drag.from !== index;
    return {
      "data-insert": inserting
        ? drag.from < index
          ? "after"
          : "before"
        : undefined,
      onDragStart(event: DragEvent) {
        if (value == null) return;
        event.dataTransfer.effectAllowed = "move";
        event.dataTransfer.setData(type, String(value));
        setDrag({ from: index, to: index });
      },
      onDragOver: over,
      onDrop: over,
    };
  }

  return { from: drag?.from, end, row };
}
