// What a Markdown block tells its runs of pictures (ReplyImages.tsx): its text (whose pictures the viewer pages through)
// and whether they wait for a tap (`ask`: what other people wrote, where a picture may be a tracking pixel).
// First-screen code: only a context, the runs themselves load with a reply's first picture.
import { createContext } from "react";

/** Only the composer's preview may open authored app links. Shared previews default to web links. */
export const ComposerDraftPreview = createContext(false);

export interface ReplyPictures {
  text: string;
  ask: boolean;
  mid?: string;
  cwd?: string;
  /** In the composer, only authored links can open, on activation and read-only. */
  draftLinks?: boolean;
  /** The transcript item when these pictures belong to an Assistant or Agent reply. */
  replyItem?: string;
}

export const ReplyPicturesContext = createContext<ReplyPictures>({ text: "", ask: false });
