// overview.js — fleet totals, then one card per enabled tailnet and a compact
// list of the disabled ones. Every card links to the tailnet's detail page.

import {
  h,
  state,
  confFor,
  domainOf,
  hostnameOf,
  stateBadge,
  msgEl,
  enabledButton,
  pageHead,
  statCard,
  runtimeStats,
  ALL_SERVICES_RULE,
} from "./shared.js";
import { stateTone } from "./nav.js";
import { runtimeCharts } from "./charts.js";

const peersOf = (name) => state.peers.find((x) => x.name === name)?.peers || [];
const svcsOf = (name) => state.services.find((x) => x.name === name)?.services || [];
const nSel = (xs) => xs.filter((x) => x.selected).length;

// metric is one labelled number inside a card.
const metric = (label, value, tone, title) =>
  h(
    "div",
    { class: "metric" + (tone ? " metric--" + tone : ""), ...(title ? { title } : {}) },
    h("span", { class: "metric__value" }, value),
    h("span", { class: "metric__label" }, label),
  );

// modeChips names how a tailnet selects: the blanket switches and rule count.
function modeChips(tc) {
  const rules = (tc.auto_select || []).filter((r) => r !== ALL_SERVICES_RULE);
  const out = [];
  if (tc.allow_all) out.push("all hosts");
  if ((tc.auto_select || []).includes(ALL_SERVICES_RULE)) out.push("all services");
  if (rules.length) out.push(`${rules.length} auto rule${rules.length === 1 ? "" : "s"}`);
  if ((tc.locked || []).length) out.push(`${tc.locked.length} locked`);
  return out.map((t) => h("span", { class: "tag" }, t));
}

function tailnetCard(s) {
  const tc = confFor(s.name);
  const href = `#/tailnet/${encodeURIComponent(s.name)}`;
  const live = s.state === "Running";
  const peers = peersOf(s.name);
  const services = svcsOf(s.name);
  const pSel = nSel(peers);
  const sSel = nSel(services);
  const exp = s.selected ?? 0;
  const short = live && exp < pSel + sSel;
  const downSel = peers.filter((p) => p.selected && !p.online).length;

  return h(
    "article",
    {
      class: "card card--" + stateTone(s, tc),
      onclick: (e) => {
        if (!e.target.closest("button, a")) location.hash = href;
      },
    },
    h(
      "header",
      { class: "card__head" },
      h("a", { class: "card__title", href }, s.name),
      stateBadge(s.state),
    ),
    live
      ? h(
          "div",
          { class: "card__metrics" },
          metric("peers up", `${s.up ?? 0}/${s.peers ?? 0}`),
          metric("selected", String(pSel + sSel), null, `${pSel} peers · ${sSel} services`),
          metric("exposed", `${exp}/${pSel + sSel}`, short ? "warn" : null,
            short ? `${pSel + sSel - exp} selected but not in the hosts file — open the tailnet for the errors` : "in the hosts file / selected"),
          metric("offline", String(downSel), downSel ? "warn" : null, "selected peers that are offline"),
        )
      : h("p", { class: "card__note" },
          s.state === "NeedsLogin" ? "waiting for login — open it and click Log in" : `not running (${s.state || "unknown"})`),
    h(
      "dl",
      { class: "card__facts" },
      h("dt", {}, "domain"), h("dd", {}, domainOf(tc)),
      h("dt", {}, "suffix"), h("dd", {}, s.suffix || "—"),
      h("dt", {}, "node"), h("dd", {}, `${s.hostname || hostnameOf(tc)} · ${s.assigned_ip || "—"}`),
    ),
    h(
      "footer",
      { class: "card__foot" },
      h("div", { class: "card__tags" }, ...modeChips(tc)),
      enabledButton(s.name),
    ),
    state.msgs[s.name] ? h("div", { role: "status" }, msgEl(state.msgs[s.name])) : null,
  );
}

export function renderOverview(root) {
  root.replaceChildren();

  const st = state.status;
  const cfg = state.config;
  const sum = (xs, f) => xs.reduce((n, s) => n + f(s), 0);
  const on = st.filter((s) => confFor(s.name).enabled !== false);
  const off = st.filter((s) => confFor(s.name).enabled === false);
  const running = on.filter((s) => s.state === "Running").length;
  const peersSel = sum(st, (s) => nSel(peersOf(s.name)));
  const svcsSel = sum(st, (s) => nSel(svcsOf(s.name)));
  const exposed = sum(st, (s) => s.selected || 0);
  const downSel = sum(st, (s) => peersOf(s.name).filter((p) => p.selected && !p.online).length);

  root.append(
    pageHead({
      title: "Overview",
      meta: [
        ["dns", cfg?.dns_listen || "127.0.0.1:53"],
        ["hosts file", cfg?.hosts_file || "/etc/hosts"],
      ],
      actions: [h("a", { class: "btn", href: "#/config" }, "Add tailnet")],
    }),
  );

  if (state.pageMsg) root.append(msgEl(state.pageMsg));

  if (!st.length) {
    root.append(
      h(
        "div",
        { class: "empty" },
        h("p", {}, "no tailnets configured yet"),
        h("a", { class: "btn btn--primary", href: "#/config" }, "add your first tailnet"),
      ),
    );
    return;
  }

  root.append(
    h(
      "div",
      { class: "stats" },
      statCard("tailnets running", `${running} / ${on.length}`, off.length ? `${off.length} disabled` : "all enabled",
        running === on.length ? "ok" : "warn"),
      statCard("peers up", `${sum(on, (s) => s.up || 0)} / ${sum(on, (s) => s.peers || 0)}`, `${peersSel} selected`),
      statCard("services", String(sum(st, (s) => svcsOf(s.name).length)), `${svcsSel} selected`),
      statCard("exposed", `${exposed} / ${peersSel + svcsSel}`, "in the hosts file / selected",
        exposed < peersSel + svcsSel ? "warn" : "ok"),
      downSel ? statCard("selected offline", String(downSel), "names resolve, connections time out", "warn") : null,
    ),
  );

  if (on.length) {
    root.append(h("div", { class: "cards" }, ...on.map(tailnetCard)));
  }

  // the daemon and every tailnet summed; each poll refills both in place
  root.append(h("h2", { class: "section" }, "Runtime"), runtimeStats(), runtimeCharts());

  if (off.length) {
    root.append(
      h("h2", { class: "section" }, `Disabled · ${off.length}`),
      h(
        "ul",
        { class: "list" },
        ...off.map((s) => {
          const tc = confFor(s.name);
          return h(
            "li",
            { class: "list__row" },
            h("a", { class: "list__name", href: `#/tailnet/${encodeURIComponent(s.name)}` }, s.name),
            h("span", { class: "list__meta" }, `${domainOf(tc)} · ${tc.cidr || "—"} · ${tc.tun || "—"}`),
            state.msgs[s.name] ? msgEl(state.msgs[s.name]) : null,
            enabledButton(s.name),
          );
        }),
      ),
    );
  }
}
