import { useState } from "react";

// Page and merge drags share the insertion rule, but each accepts only its
// own transfer type. Never intercept files dropped for upload.
export default function useDragOrder(type, move) {
  const [drag, setDrag] = useState(null);
  const end = () => setDrag(null);

  function target(event, to) {
    if (!drag || !Array.from(event.dataTransfer.types).includes(type)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "move";
    if (event.type === "drop") {
      end();
      move(drag.from, to);
    } else if (drag.to !== to) setDrag({ ...drag, to });
  }

  function row(index, value) {
    const over = (event) => target(event, index);
    const inserting = drag?.to === index && drag.from !== index;
    return {
      "data-insert": inserting ? (drag.from < index ? "after" : "before") : undefined,
      onDragStart(event) {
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
