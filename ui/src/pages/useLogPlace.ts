import { useCallback, useEffect, useLayoutEffect, useRef, type RefObject } from "react";

// The line at the top of a log, how far below the log's top edge it starts
// (above it when negative), and its height then.
interface Place {
  line: Element;
  offset: number;
  height: number;
}

/**
 * useLogPlace keeps a log where its reader left it when its lines are laid out
 * again, which full screen and wrapping do: the end stays in view, or else the
 * line at the top stays there. The caller runs the function it returns once
 * new lines are in the log.
 */
export function useLogPlace(log: RefObject<HTMLElement | null>, wrap?: boolean): () => void {
  // Undefined while the log has no lines.
  const place = useRef<Place | "end" | undefined>(undefined);
  // The log as it was last put back. No top once the reader has scrolled.
  const putBack = useRef<{ top?: number; width: number; height: number }>({ width: 0, height: 0 });

  const restore = useCallback(() => {
    const element = log.current!;
    const was = place.current;
    if (was === "end") {
      element.scrollTop = element.scrollHeight;
    } else if (was) {
      const now = was.line.getBoundingClientRect();
      // A line the top edge cuts is cut at the same part of it, however many
      // rows it takes now.
      const offset = was.offset < 0 ? was.offset * (now.height / was.height) : was.offset;
      element.scrollTop += now.top - element.getBoundingClientRect().top - offset;
    }
    putBack.current = { top: element.scrollTop, width: element.clientWidth, height: element.clientHeight };
  }, [log]);

  const record = useCallback(() => {
    const element = log.current!;
    const { top, width, height } = putBack.current;
    // Resized since, and the observer is about to put it back.
    if (element.clientWidth !== width || element.clientHeight !== height) return;
    // Not scrolled since. Its line may not be at the top: a log that fits the
    // screen has no room to scroll, and leaving full screen needs the line.
    const was = place.current;
    if (was && was !== "end" && was.line.isConnected && element.scrollTop === top) return;
    putBack.current.top = undefined;
    const atEnd = element.scrollTop + element.clientHeight >= element.scrollHeight - 1;
    place.current = atEnd ? "end" : topLine(element);
  }, [log]);

  useLayoutEffect(restore, [restore, wrap]);
  useEffect(() => {
    const element = log.current!;
    const observer = new ResizeObserver(restore);
    observer.observe(element);
    element.addEventListener("scroll", record, { passive: true });
    return () => {
      observer.disconnect();
      element.removeEventListener("scroll", record);
    };
  }, [log, record, restore]);
  return record;
}

// topLine is the first line that ends below the log's top edge. The children
// of a log are its lines, top to bottom, so it is found by halving.
function topLine(log: HTMLElement): Place | undefined {
  const top = log.getBoundingClientRect().top;
  let low = 0;
  let high = log.children.length - 1;
  while (low < high) {
    const middle = (low + high) >> 1;
    if (log.children[middle].getBoundingClientRect().bottom > top) high = middle;
    else low = middle + 1;
  }
  const line = log.children[low];
  if (!line) return undefined;
  const at = line.getBoundingClientRect();
  return { line, offset: at.top - top, height: at.height };
}
