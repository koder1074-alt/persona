// What waits above the composer's input (#29430), in the order the sent message reads it: attachments (pictures, then
// files), references (context chips, forwards, the quote, the comments), then pasted text. Past STAGED_MAX it scrolls
// inside, so the field keeps its room, and fades the edge that has more past it as a folded bubble does (fold-scroll.tsx).
// It clips only while it scrolls: under the cap a tile's corner ×, its touch area and focus rings reach past its edge
// as they do elsewhere. Something added while it scrolls is scrolled into its view, so its arrival is seen.
import { useLayoutEffect, useRef, type ReactNode } from "react";
import { onDemand } from "../../lib/on-demand";
import { STAGED_MAX } from "./dock";

const stagedScroll = onDemand(() => import("./staged-scroll"));

export function ComposerStagedArea({ children }: { children: ReactNode }) {
  const outer = useRef<HTMLDivElement>(null);
  // Keep the same tiles and a native scroll area while the measurement and auto-reveal code loads.
  const scroll = stagedScroll.useModule();
  useLayoutEffect(() => {
    if (outer.current && scroll) return scroll.observeStaged(outer.current);
  }, [scroll]);
  return (
    <div ref={outer} data-composer-staged-area className="min-h-0 overflow-y-auto overscroll-contain" style={{ maxHeight: STAGED_MAX }}>
      <div className="flex flex-col gap-1.5">
        {children}
      </div>
    </div>
  );
}
