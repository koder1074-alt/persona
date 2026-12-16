import { FOLD_SCROLL, foldFade, moreAbove, moreBelow } from "./fold-scroll";

/** One staged item: a picture or file tile, a context chip, a forward, the quote, a comment, a pasted-text chip. */
const ITEM = "[data-attachment-id], [data-composer-attachments] > [data-state], [data-context-chips] > *, [data-forward-bar], [data-quote-bar], [data-comment-preview], [data-pasted-chip]";

/** Scrolls `box` the least that shows all of `item` (never the page around it, as scrollIntoView would). */
function reveal(box: HTMLElement, item: Element) {
  const b = box.getBoundingClientRect();
  const r = item.getBoundingClientRect();
  if (r.top < b.top) box.scrollTop -= b.top - r.top;
  else if (r.bottom > b.bottom) box.scrollTop += Math.min(r.bottom - b.bottom, r.top - b.top);
}

// Keep the tiles mounted. Only enhance scrolling once there is something in the tray.
export function observeStaged(box: HTMLElement) {
  const list = box.firstElementChild as HTMLElement;
  const fade = () => {
    const mask = foldFade(moreAbove(box), moreBelow(box)) ?? "";
    box.style.maskImage = box.style.webkitMaskImage = mask;
  };
  const measure = () => {
    const scrolls = list.offsetHeight > box.clientHeight + 1;
    box.classList.toggle("overflow-y-auto", scrolls);
    box.toggleAttribute(FOLD_SCROLL, scrolls);
    if (scrolls) fade();
    else box.style.maskImage = box.style.webkitMaskImage = "";
  };
  const resize = typeof ResizeObserver !== "undefined" ? new ResizeObserver(measure) : null;
  resize?.observe(box);
  resize?.observe(list);
  measure();
  const added = new MutationObserver((records) => {
    let arrived: Element | null = null;
    for (const record of records) for (const node of record.addedNodes) {
      if (!(node instanceof Element)) continue;
      const item = node.matches(ITEM) ? node : node.querySelector(ITEM);
      if (item) arrived = item;
    }
    if (!arrived || !list.contains(arrived)) return;
    measure();
    if (box.hasAttribute(FOLD_SCROLL)) reveal(box, arrived);
  });
  added.observe(list, { childList: true, subtree: true });
  box.addEventListener("scroll", fade);
  return () => {
    resize?.disconnect();
    added.disconnect();
    box.removeEventListener("scroll", fade);
  };
}
