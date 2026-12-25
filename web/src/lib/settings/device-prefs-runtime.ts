import { send } from "../store";
import {
  accentChoice,
  CHAT_COMPOSER_WIDTH_KEY,
  CHAT_WIDTH_KEY,
  chatWidths,
  replyHighlight,
  saveLook,
  setAccentChoice,
  setReplyHighlight,
  setSurfaceStyle,
  setTextSize,
  setTrayHeight,
  setUiPreset,
  surfaceStyle,
  textSize,
  trayHeight,
  uiPreset,
} from "../../ui/look";
import { setTone, tone } from "../../ui/tone";
import { setTheme, themePreference } from "./theme";
import { devicePrefReceiver } from "./device-prefs";

/** Lazy-loaded live device preference handler, kept off the first-screen bundle until a request arrives. */
export const receiveDevicePref = devicePrefReceiver({
  theme: { read: themePreference, write: setTheme },
  textSize: { read: textSize, write: setTextSize },
  accent: { read: accentChoice, write: setAccentChoice },
  replyHighlight: { read: replyHighlight, write: setReplyHighlight },
  surfaceStyle: { read: surfaceStyle, write: setSurfaceStyle },
  uiPreset: { read: uiPreset, write: setUiPreset },
  lightTone: { read: () => tone("light"), write: (value) => setTone("light", value) },
  darkTone: { read: () => tone("dark"), write: (value) => setTone("dark", value) },
  chatWidth: { read: () => chatWidths()[0], write: (value) => saveLook(CHAT_WIDTH_KEY, value === "comfort" ? null : value) },
  chatComposerWidth: { read: () => chatWidths()[1], write: (value) => saveLook(CHAT_COMPOSER_WIDTH_KEY, value === "match" ? null : value) },
  trayHeight: {
    read: () => `pct${trayHeight()}`,
    write: (value) => setTrayHeight(value.slice(3) as "50" | "60" | "70" | "80" | "90"),
  },
  followLanguage: () => location.reload(),
}, (receipt) => send({ ...receipt }));
