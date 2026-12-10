// nav.js — the sidebar: Overview / Config plus one entry per tailnet with its
// live state, so every tailnet is one click away from any page. Disabled
// tailnets fold into their own group — they are off on purpose.

import { h, $, state, confFor } from "./shared.js";

// stateTone maps a tailnet's state to the dot colour used across the UI.
export function stateTone(s, tc) {
  if (tc?.enabled === false) return "idle";
  const st = s?.state;
  if (st === "Running") return "ok";
  if (st === "NeedsLogin" || st === "Starting" || st === "NoState") return "warn";
  return "err";
}

function navLink(href, label, active, extra = []) {
  return h(
    "a",
    {
      class: "sidenav__link" + (active ? " is-active" : ""),
      href,
      ...(active ? { "aria-current": "page" } : {}),
    },
    label,
    ...extra,
  );
}

function tailnetLink(s, route) {
  const tc = confFor(s.name);
  const active = route.view === "tailnet" && route.name === s.name;
  const live = s.state === "Running";
  return navLink(
    `#/tailnet/${encodeURIComponent(s.name)}`,
    h("span", { class: "sidenav__name" },
      h("span", { class: "dot dot--" + stateTone(s, tc), title: tc.enabled === false ? "disabled" : s.state || "unknown" }),
      s.name),
    active,
    live ? [h("span", { class: "sidenav__count", title: "peers up / total" }, `${s.up ?? 0}/${s.peers ?? 0}`)] : [],
  );
}

export function renderNav(route) {
  const nav = $("#sidenav");
  if (!nav) return;
  const on = state.status.filter((s) => confFor(s.name).enabled !== false);
  const off = state.status.filter((s) => confFor(s.name).enabled === false);
  // keep the disabled group's open/closed state across repaints
  const offOpen = nav.querySelector("details.sidenav__off")?.open ?? false;

  nav.replaceChildren(
    navLink("#/", "Overview", route.view === "overview"),
    navLink("#/config", "Config", route.view === "config"),
    h("div", { class: "sidenav__heading" }, "Tailnets",
      h("a", { class: "sidenav__add", href: "#/config", title: "add a tailnet" }, "+")),
    ...(on.length ? on.map((s) => tailnetLink(s, route)) : [h("p", { class: "sidenav__empty" }, "none enabled")]),
    off.length
      ? h(
          "details",
          { class: "sidenav__off", ...(offOpen || off.some((s) => route.name === s.name) ? { open: true } : {}) },
          h("summary", { class: "sidenav__heading sidenav__heading--toggle" }, `Disabled · ${off.length}`),
          ...off.map((s) => tailnetLink(s, route)),
        )
      : null,
  );
}
