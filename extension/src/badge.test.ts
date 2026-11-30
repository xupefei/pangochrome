import { existsSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { badgeFor, ICON_PATHS, type BadgeView } from "./badge";
import type { HelperStatus } from "./messages";
import type { Phase, State } from "./protocol";

const READY: HelperStatus = { kind: "ready" };

function stateIn(phase: Phase, extra: Partial<State> = {}): State {
  return { phase, orgs: [], sites: [], routes: { hosts: [], cidrs: [] }, ...extra };
}

type Shown = Pick<BadgeView, "text" | "icon">;

const OFF: Shown = { text: "", icon: "off" };
const ON: Shown = { text: "", icon: "on" };
const EXIT: Shown = { text: "EXIT", icon: "on" };
const BLOCKED: Shown = { text: "...", icon: "off" };
const ERROR: Shown = { text: "!", icon: "off" };

const EXIT_ACTIVE = { siteResourceId: 1, name: "Gateway", active: true };
const EXIT_PENDING = { ...EXIT_ACTIVE, active: false };

describe("badgeFor", () => {
  it("shows an error when the helper is missing, not allowed or failed", () => {
    expect(badgeFor({ helper: { kind: "notInstalled" }, state: null, error: null, mode: null })).toMatchObject(
      ERROR,
    );
    expect(
      badgeFor({ helper: { kind: "notAllowed" }, state: null, error: null, mode: "failClosed" }),
    ).toMatchObject(ERROR);
    expect(
      badgeFor({ helper: { kind: "failed", message: "x" }, state: null, error: null, mode: "failClosed" }),
    ).toMatchObject(ERROR);
  });

  it("shows an error for a routing or connect failure, or a state error", () => {
    expect(badgeFor({ helper: READY, state: stateIn("disconnected"), error: "x", mode: null })).toMatchObject(
      ERROR,
    );
    expect(
      badgeFor({ helper: READY, state: stateIn("disconnected", { error: "x" }), error: null, mode: "failClosed" }),
    ).toMatchObject(ERROR);
  });

  it("keeps the colour icon under an error while the connected PAC is in effect", () => {
    const connected = stateIn("connected");
    expect(badgeFor({ helper: READY, state: connected, error: "x", mode: "connected" })).toMatchObject({
      text: "!",
      icon: "on",
    });
    expect(
      badgeFor({ helper: READY, state: stateIn("connected", { error: "x" }), error: null, mode: "connected" }),
    ).toMatchObject({ text: "!", icon: "on" });
  });

  it('shows "..." while the fail-closed PAC is in effect, even before the helper is ready', () => {
    expect(badgeFor({ helper: { kind: "starting" }, state: null, error: null, mode: "failClosed" })).toMatchObject(
      BLOCKED,
    );
    expect(
      badgeFor({ helper: READY, state: stateIn("connecting"), error: null, mode: "failClosed" }),
    ).toMatchObject(BLOCKED);
  });

  it("shows the colour icon without text when the connected PAC is in effect and no exit node is chosen", () => {
    expect(badgeFor({ helper: READY, state: stateIn("connected"), error: null, mode: "connected" })).toMatchObject(
      ON,
    );
  });

  it('shows EXIT when the exit node is active, and "..." on the colour icon while it is not active yet', () => {
    const active = stateIn("connected", { exitNode: EXIT_ACTIVE });
    expect(badgeFor({ helper: READY, state: active, error: null, mode: "connected" })).toMatchObject(EXIT);
    const pending = stateIn("connected", { exitNode: EXIT_PENDING });
    expect(badgeFor({ helper: READY, state: pending, error: null, mode: "connected" })).toMatchObject({
      text: "...",
      icon: "on",
    });
  });

  it("shows the grey icon while the helper restarts, even if the connected PAC is still applied", () => {
    expect(
      badgeFor({ helper: { kind: "starting" }, state: stateIn("connected"), error: null, mode: "connected" }),
    ).toMatchObject(OFF);
  });

  it("shows the grey icon while the proxy is clear, was not written or is not ours", () => {
    const connected = stateIn("connected");
    expect(badgeFor({ helper: READY, state: connected, error: null, mode: "clear" })).toMatchObject(OFF);
    expect(badgeFor({ helper: READY, state: connected, error: null, mode: null })).toMatchObject(OFF);
  });

  it("shows the grey icon when the user has turned the connection off", () => {
    expect(badgeFor({ helper: READY, state: stateIn("disconnected"), error: null, mode: "clear" })).toMatchObject(
      OFF,
    );
    expect(badgeFor({ helper: READY, state: stateIn("loggedOut"), error: null, mode: "clear" })).toMatchObject(OFF);
  });
});

describe("ICON_PATHS", () => {
  it("points at icons that the build ships", () => {
    for (const paths of Object.values(ICON_PATHS)) {
      for (const path of Object.values(paths)) {
        expect(existsSync(new URL(`../static/${path}`, import.meta.url))).toBe(true);
      }
    }
  });
});
