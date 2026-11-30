import type { HelperStatus } from "./messages";
import type { State } from "./protocol";
import type { ProxyMode } from "./routing";

/** The toolbar icon set: "on" is in colour, "off" is grey. */
export type IconStyle = "on" | "off";

export const ICON_PATHS: Record<IconStyle, Record<number, string>> = {
  on: { 16: "icons/icon-16.png", 32: "icons/icon-32.png", 48: "icons/icon-48.png" },
  off: { 16: "icons/icon-off-16.png", 32: "icons/icon-off-32.png", 48: "icons/icon-off-48.png" },
};

export interface BadgeView {
  text: string;
  color: string;
  icon: IconStyle;
}

type BadgeText = Omit<BadgeView, "icon">;

const NONE: BadgeText = { text: "", color: "#6B6B6B" };
const EXIT: BadgeText = { text: "EXIT", color: "#4C78C6" };
const BLOCKED: BadgeText = { text: "...", color: "#D93025" };
const ERROR: BadgeText = { text: "!", color: "#E5832A" };

export interface BadgeInput {
  helper: HelperStatus;
  state: State | null;
  error: string | null;
  /**
   * The routing mode in effect. Null when the last proxy write failed, none was made,
   * or another extension controls the proxy settings.
   */
  mode: ProxyMode | null;
}

/**
 * Shows what the browser routes, not what the helper reports. The icon is in colour
 * while the connected PAC is in effect. The text adds EXIT for an active exit node,
 * "..." while traffic is blocked and "!" for an error.
 */
export function badgeFor(input: BadgeInput): BadgeView {
  const inTunnel = input.helper.kind === "ready" && input.mode === "connected" && input.state !== null;
  return { ...badgeText(input), icon: inTunnel ? "on" : "off" };
}

/** "..." also shows while an exit node is chosen but not yet active. */
function badgeText(input: BadgeInput): BadgeText {
  const { helper, state, mode } = input;
  if (helper.kind === "notInstalled" || helper.kind === "notAllowed" || helper.kind === "failed") {
    return ERROR;
  }
  if (input.error !== null || state?.error) return ERROR;
  if (mode === "failClosed") return BLOCKED;
  if (mode === "connected" && state?.exitNode) return state.exitNode.active ? EXIT : BLOCKED;
  return NONE;
}
