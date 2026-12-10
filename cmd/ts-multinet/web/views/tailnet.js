// tailnet.js — per-tailnet detail: header with the login affordance, then
// Peers, Services, and Settings (including maintenance and identity reset).

import {
  h,
  state,
  confFor,
  slug,
  domainOf,
  hostnameOf,
  stateBadge,
  msgEl,
  fieldRow,
  textInput,
  infoRow,
  skipSection,
  PEER_CAP,
  doLogin,
  setDomain,
  setHostname,
  setCIDR,
  setTUN,
  setAllowAll,
  selectAll,
  setLock,
  testHost,
  togglePeer,
  forgetPeer,
  clearSelections,
  addAutoRule,
  removeAutoRule,
  restartTailnet,
  setNativeDNS,
  setDomainHosts,
  setAuthKey,
  setReportPosture,
  previewPosture,
  enabledButton,
  pageHead,
  statCard,
  runtimeStats,
  blanketBar,
  resetIdentity,
  peerCols,
  setPeerCol,
  svcCols,
  setSvcCol,
  probePeers,
  removeTailnet,
} from "./shared.js";
import { runtimeCharts } from "./charts.js";

const inConfig = (name) =>
  (state.config?.tailnets || []).some((t) => t.name === name);

// peers-table columns (key → header label); visibility is per-browser
// (peerCols in shared.js), toggled from the toolbar's "columns" menu.
const PEER_COLS = [
  ["name", "name"],
  ["fqdn", "fqdn"],
  ["ip", "tailnet ip"],
  ["os", "os"],
  ["state", "state"],
  ["services", "services"],
  ["tags", "tags"],
];

// services-table columns, same mechanism (svcCols in shared.js).
const SVC_COLS = [
  ["name", "name"],
  ["display", "display"],
  ["vip", "vip"],
  ["ports", "ports"],
];

// --- connectivity -------------------------------------------------------------

// testCell adds a per-row "test" button plus its result span. The probe writes
// only into that span — no shared state — so testing a row never re-renders (or
// scroll-resets) the table the user is reading.
function testCell(cell, host, port) {
  const out = h("span", { class: "test-result" });
  const btn = h(
    "button",
    {
      class: "btn btn--tiny",
      type: "button",
      title: `resolve and dial ${host}:${port}`,
      onclick: async (e) => {
        const b = e.currentTarget;
        b.disabled = true;
        out.className = "test-result";
        out.textContent = "testing…";
        out.title = "";
        try {
          const r = await testHost(host, port);
          out.textContent = checkLabel(r, port);
          out.className = "test-result test-result--" + checkClass(r);
          out.title = r.detail || "";
        } catch (err) {
          out.textContent = "error";
          out.className = "test-result test-result--err";
          out.title = err.message;
        }
        b.disabled = false;
      },
    },
    "test",
  );
  cell.append(btn, out);
}

// lockCell adds the per-row pin toggle: a locked essential survives
// clear-all and blocks disabling the tailnet (jumpboxes, logging, metrics).
// Unlocking releases the pin; unselecting stays a separate, deliberate click.
function lockCell(cell, name, resource, locked) {
  cell.append(
    h(
      "button",
      {
        class: "btn btn--tiny",
        type: "button",
        title: locked
          ? "unlock — releases the pin; the selection stays until forgotten"
          : "lock — pin as an essential: survives clear-all, blocks disabling the tailnet",
        onclick: () => setLock(name, resource, !locked),
      },
      locked ? "🔒 unlock" : "lock",
    ),
  );
}

// checkClass maps a /check result to a colour: open is the only success.
const checkClass = (r) =>
  r.result === "open" ? "ok" : r.result === "unreachable" ? "err" : "warn";

// checkLabel names the port actually dialled, so an unreachable verdict is
// never ambiguous about what was tried.
const checkLabel = (r, port) =>
  r.result === "open"
    ? `open :${port} · ${r.latency_ms}ms`
    : (r.result || "error").replace(/_/g, " ");

// rowHost/rowPort pick what a peer's test dials: its MagicDNS fqdn, on the
// first port `probe ports` found (or a previously-returned service), else 80.
const rowHost = (p, s) => p.fqdn || p.name + "." + (s?.suffix || "");
const rowPort = (name, p) =>
  state.probed[name]?.[p.name]?.[0] ?? p.services?.[0] ?? 80;

// svcHost/svcPort do the same for a service, which is addressed by its
// MagicDNS label rather than its VIP (registry.locate resolves names, not IPs).
const svcHost = (svc, s, tc) =>
  svc.name.replace(/^svc:/i, "") + "." + (s?.suffix || domainOf(tc));
const svcPort = (svc) => {
  const m = String((svc.ports || [])[0] || "").match(/\d+/);
  return m ? Number(m[0]) : 80;
};

// --- header + health ------------------------------------------------------------

const dnsLabel = (reg) =>
  reg === true ? "registered" : reg === false ? "hosts file only" : "unknown";

// statsGrid is the at-a-glance health of this tailnet, so "it works" is
// visible instead of assumed. `exposed` pairs the live hosts-block count with
// the effective selection (explicit, locked, allow-all, auto rules) — a gap is
// the drift worth seeing; selected-but-offline peers are the other trap (the
// name resolves, the connection times out).
function statsGrid(s, name) {
  if (!s || s.state !== "Running") {
    return h(
      "div",
      { class: "stats" },
      statCard("status", s?.state || "stopped", confFor(name).enabled === false
        ? "click Enable to start it — identity and login are kept"
        : "peers and services appear once the node is Running", "idle"),
    );
  }
  const peers = state.peers.find((x) => x.name === name)?.peers || [];
  const services = state.services.find((x) => x.name === name)?.services || [];
  const pSel = peers.filter((p) => p.selected).length;
  const sSel = services.filter((x) => x.selected).length;
  const downSel = peers.filter((p) => p.selected && !p.online);
  const wanted = pSel + sSel;
  const live = s.selected ?? 0;
  const reg = s.dns_registered;
  return h(
    "div",
    { class: "stats" },
    statCard("dns", dnsLabel(reg), "systemd-resolved routing",
      reg === true ? "ok" : reg === false ? "warn" : "idle"),
    statCard("peers up", `${s.up ?? 0} / ${s.peers ?? 0}`, `${pSel} selected`),
    statCard("services", String(services.length), `${sSel} selected`),
    statCard("exposed", `${live} / ${wanted}`, "in the hosts file / selected",
      live < wanted ? "warn" : "ok",
      live < wanted ? `${wanted - live} selected resource(s) are not in the hosts file` : ""),
    downSel.length
      ? statCard("selected offline", String(downSel.length),
          "names resolve, connections time out", "warn",
          downSel.map((p) => p.name).join(", "))
      : null,
  );
}

export function renderTailnet(root, name, tab) {
  if (skipSection("detail-body")) return false; // don't stomp a focused input

  const s = state.status.find((x) => x.name === name) || null;
  const tc = confFor(name);
  const activeTab = ["settings", "services", "runtime"].includes(tab) ? tab : "peers";
  root.replaceChildren();

  if (!s && !inConfig(name)) {
    root.append(
      h(
        "div",
        { class: "empty" },
        h("p", {}, `no tailnet named "${name}"`),
        h("a", { class: "btn", href: "#/" }, "back to overview"),
      ),
    );
    return true;
  }

  // header actions: Login belongs to a node waiting for it (a disabled
  // tailnet is off on purpose — Enable sits next to it instead)
  const actions = [];
  if (tc.enabled !== false && (!s || s.state === "NeedsLogin")) {
    actions.push(h("button", { class: "btn btn--primary", type: "button", onclick: () => doLogin(name) }, "Log in"));
  }
  if (s?.state === "Running") {
    actions.push(h("button", { class: "btn", type: "button", title: "stop and start this node in place — state and login are kept", onclick: () => restartTailnet(name) }, "Restart"));
  }
  actions.push(enabledButton(name));

  root.append(
    pageHead({
      crumbs: [["Overview", "#/"], [name]],
      title: name,
      badge: tc.enabled === false ? h("span", { class: "badge" }, "disabled") : stateBadge(s?.state),
      meta: [
        ["hostname", s?.hostname || hostnameOf(tc)],
        ["node ip", s?.assigned_ip],
        ["suffix", s?.suffix],
        ["domain", domainOf(tc)],
      ],
      actions,
    }),
  );

  const msg = msgEl(state.msgs[name]);
  if (msg) root.append(msg);

  root.append(statsGrid(s, name));

  const peers = state.peers.find((x) => x.name === name)?.peers || [];
  const services = state.services.find((x) => x.name === name)?.services || [];
  const count = (xs) => h("span", { class: "tabs__count" }, `${xs.filter((x) => x.selected).length}/${xs.length}`);
  root.append(
    h(
      "nav",
      { class: "tabs", "aria-label": "Tailnet sections" },
      ...[
        ["peers", "", "Peers", count(peers)],
        ["services", "/services", "Services", count(services)],
        ["runtime", "/runtime", "Runtime", null],
        ["settings", "/settings", "Settings", null],
      ].map(([key, path, label, badge]) =>
        h(
          "a",
          {
            class: "tabs__tab" + (activeTab === key ? " is-active" : ""),
            href: `#/tailnet/${encodeURIComponent(name)}${path}`,
            ...(activeTab === key ? { "aria-current": "page" } : {}),
          },
          label,
          badge,
        ),
      ),
    ),
  );

  const body = h("div", { id: "detail-body" });
  root.append(body);
  if (activeTab === "settings") renderSettings(body, name, s, tc);
  else if (activeTab === "services") renderServices(body, name, s, tc);
  else if (activeTab === "runtime") body.append(runtimeStats(name), runtimeCharts(name)); // each poll refills both in place
  else renderPeers(body, name, s, tc);
  return true;
}


// sectionRow is a full-width group header inside a table body.
function sectionRow(span, label) {
  return h(
    "tr",
    { class: "section-row" },
    h("td", { colspan: "" + span }, label),
  );
}

// One-click rule toggles: the tag/port text shown in a row IS the rule —
// click adds it (every matching resource lands live), click again removes
// it. Same rules the Settings chips and `ts-multinet auto` manage.
const ruleChip = (tc, name, rule) => {
  const on = (tc.auto_select || []).includes(rule);
  return h(
    "button",
    {
      class: "chip chip--rule" + (on ? " is-on" : ""),
      type: "button",
      title: on
        ? `remove rule ${rule} — stops auto-selecting what it matches`
        : `auto-select everything matching ${rule}`,
      onclick: () => (on ? removeAutoRule(name, rule) : addAutoRule(name, rule)),
    },
    rule,
  );
};

// ruleSuggestions feeds the add-rule input's native autocomplete (datalist):
// every tag, advertised port, and service name visible on this tailnet —
// the rules the data supports, not a hardcoded list.
const ruleSuggestions = (name, tc) => {
  const seen = new Set(tc.auto_select || []);
  const out = [];
  const push = (r) => {
    if (!seen.has(r)) {
      seen.add(r);
      out.push(r);
    }
  };
  for (const tp of state.peers) {
    if (tp.name !== name) continue;
    for (const p of tp.peers || []) for (const t of p.tags || []) push(t);
  }
  for (const ts of state.services) {
    if (ts.name !== name) continue;
    for (const s of ts.services || []) {
      for (const p of s.ports || []) if (/^(tcp|udp):/.test(p)) push(p);
      push(s.name); // svc:label — an exact-name rule, same as selecting it
    }
  }
  return out.slice(0, 60);
};

// --- peers --------------------------------------------------------------------

function renderPeers(root, name, s, tc) {
  const tp = state.peers.find((p) => p.name === name);
  const peers = tp?.peers || [];
  const locked = new Set(tc.locked || []);
  // the server computes the effective selection (resources ∪ locked ∪
  // allow_all ∪ auto rules) — same union resolveSelections applies — so the
  // checkbox can't disagree with the hosts block. `explicit` distinguishes
  // a rule-matched row (forget refuses; explains itself) from a listed one.
  const explicit = new Set([...(tc.resources || []), ...(tc.locked || [])]);

  const count = h("span", { class: "hint" });
  const tbody = h("tbody");
  const theadRow = h("tr", {}); // rebuilt per render — column visibility can change

  const renderRows = () => {
    const cols = peerCols();
    const span = 1 + PEER_COLS.filter(([k]) => cols[k]).length;
    // read the filter here, not once at render time: the search box updates
    // state and calls renderRows(), so a closed-over value would never see it
    const filter = state.peerFilter[name] || "";
    const matches = (p) =>
      !filter ||
      (p.name || "").toLowerCase().includes(filter) ||
      (p.fqdn || "").toLowerCase().includes(filter);
    theadRow.replaceChildren(
      h("th", {}),
      ...PEER_COLS.filter(([k]) => cols[k]).map(([k, label]) =>
        h("th", k === "fqdn" ? { class: "col-fqdn" } : {}, label),
      ),
    );
    tbody.replaceChildren();
    const hit = peers
      .filter(matches)
      .filter((p) => !state.hideInactive[name] || p.online);
    // selected rows go first in their own section and are never capped —
    // the cap only trims the unselected rest
    const hitSel = hit.filter((p) => p.selected);
    const hitRest = hit.filter((p) => !p.selected);
    const rest = state.showAll[name] ? hitRest : hitRest.slice(0, PEER_CAP);
    const shown = [...hitSel, ...rest];

    for (const p of shown) {
      if (hitSel.length && hitRest.length) {
        if (p === hitSel[0])
          tbody.append(sectionRow(span, `selected · ${hitSel.length}`));
        if (p === rest[0])
          tbody.append(sectionRow(span, `not selected · ${hitRest.length}`));
      }
      const box = tc.allow_all
        ? h("input", {
            type: "checkbox",
            checked: true,
            disabled: true,
            title: "All hosts is on — every peer is selected",
          })
        : locked.has(p.name)
          ? h("input", {
              type: "checkbox",
              checked: true,
              disabled: true,
              title: "locked — unlock to unselect",
              "aria-label": "select " + p.name,
            })
          : h("input", {
              type: "checkbox",
              "aria-label": "select " + p.name,
              ...(p.selected ? { checked: true } : {}),
              ...(p.selected && !explicit.has(p.name)
                ? {
                    title:
                      "auto-selected by a rule — remove it under Settings → auto select",
                  }
                : {}),
              onchange: (e) => togglePeer(name, p.name, e.target.checked),
            });
      const services =
        (state.probed[name]?.[p.name] || p.services || [])
          .map((x) => ":" + x)
          .join(" ") || "—";
      const cell = h("td", {}, box);
      lockCell(cell, name, p.name, locked.has(p.name));
      testCell(cell, rowHost(p, s), rowPort(name, p));
      const row = h("tr", { class: p.online ? "" : "is-down" }, cell);
      if (cols.name) row.append(h("td", {}, p.name || "(unnamed)"));
      if (cols.fqdn) row.append(h("td", { class: "col-fqdn" }, p.fqdn || "—"));
      if (cols.ip) row.append(h("td", {}, p.ip || "—"));
      if (cols.os) row.append(h("td", {}, p.os || ""));
      if (cols.state) row.append(h("td", {}, p.online ? "up" : "down"));
      if (cols.services) row.append(h("td", {}, services));
      if (cols.tags)
        row.append(
          h(
            "td",
            { class: "cell-chips" },
            ...((p.tags || []).length
              ? p.tags.map((t) => ruleChip(tc, name, t))
              : ["—"]),
          ),
        );
      tbody.append(row);
    }

    if (!shown.length) {
      const note = tp
        ? tp.suffix
          ? filter
            ? "no peers match the filter"
            : "no peers"
          : "no peers — still detecting the tailnet suffix"
        : "status unavailable";
      tbody.append(
        h("tr", {}, h("td", { colspan: "" + span, class: "empty" }, note)),
      );
    } else if (!state.showAll[name] && hitRest.length > rest.length) {
      tbody.append(
        h(
          "tr",
          {},
          h(
            "td",
            { colspan: "" + span },
            h(
              "button",
              {
                class: "btn btn--small",
                type: "button",
                onclick: () => {
                  state.showAll[name] = true;
                  renderRows();
                },
              },
              `show all ${hit.length}`,
            ),
          ),
        ),
      );
    }
    const sel = peers.filter((p) => p.selected).length;
    count.textContent = `${hit.length} shown · ${sel} selected · ${tp?.up ?? 0} up of ${peers.length}`;
  };

  const search = h("input", {
    class: "search",
    placeholder: "filter by name or fqdn",
    spellcheck: "false",
    value: state.peerFilter[name] || "",
    "aria-label": "filter peers",
    oninput: (e) => {
      state.peerFilter[name] = e.target.value.trim().toLowerCase();
      renderRows(); // rows only — the input keeps focus
    },
  });

  root.append(
    blanketBar(name),
    h(
      "div",
      { class: "toolbar" },
      search,
      h(
        "details",
        { class: "cols" },
        h("summary", { class: "btn btn--small" }, "columns"),
        h(
          "div",
          { class: "cols__menu" },
          ...PEER_COLS.map(([k, label]) =>
            h(
              "label",
              { class: "switch" },
              h("input", {
                type: "checkbox",
                ...(peerCols()[k] ? { checked: true } : {}),
                onchange: (e) => {
                  setPeerCol(k, e.target.checked);
                  renderRows(); // rows + header only — the menu stays open
                },
              }),
              " " + label,
            ),
          ),
        ),
      ),
      h(
        "button",
        {
          class: "btn btn--small",
          type: "button",
          onclick: () => probePeers(name),
        },
        "probe ports",
      ),
      h(
        "button",
        {
          class: "btn btn--small",
          type: "button",
          onclick: () => {
            state.showAll[name] = !state.showAll[name];
            renderRows();
          },
        },
        state.showAll[name] ? "cap rows" : "show all",
      ),
      h(
        "button",
        {
          class: "btn btn--small",
          type: "button",
          title: "hide offline peers",
          onclick: (e) => {
            state.hideInactive[name] = !state.hideInactive[name];
            e.target.textContent = state.hideInactive[name]
              ? "show inactive"
              : "hide inactive";
            renderRows(); // rows only — the other controls stay put
          },
        },
        state.hideInactive[name] ? "show inactive" : "hide inactive",
      ),
      h(
        "button",
        {
          class: "btn btn--small",
          type: "button",
          disabled: !peers.length,
          title:
            "select every peer on this tailnet, filter ignored; a one-time snapshot — turns All hosts off",
          onclick: () => selectAll(name, peers.map((p) => p.name)),
        },
        `select all ${peers.length}`,
      ),
      h(
        "button",
        {
          class: "btn btn--small",
          type: "button",
          title: "unselect every unlocked peer and service on this tailnet (locked essentials are kept)",
          onclick: () => clearSelections(name),
        },
        "clear all",
      ),
      count,
    ),
  );

  if (state.peerErr[name]) {
    root.append(h("div", { class: "msg msg--error" }, state.peerErr[name]));
  }
  if (tc.allow_all) {
    root.append(
      h("p", { class: "hint" }, "All hosts is on — every peer is selected; turn it off above to pick peers one by one"),
    );
  }
  if (!s || s.state === "NeedsLogin" || s.state === "parked") {
    root.append(
      h(
        "p",
        { class: "hint" },
        "the node is not Running yet — peers appear after login",
      ),
    );
  }

  root.append(
    h(
      "div",
      { class: "table-wrap" },
      h("table", {}, h("thead", {}, theadRow), tbody),
    ),
  );

  renderRows();
}

// --- services ----------------------------------------------------------------

// Advertised VIP services visible to this tailnet. Selection uses the same
// select/forget endpoints as peers (the svc: name is the resource); the Ports
// column is advertised metadata — services are never port-probed.
function renderServices(root, name, s, tc) {
  const tp = state.services.find((x) => x.name === name);
  const services = tp?.services || [];
  const locked = new Set(tc.locked || []);
  // server-side effective selection (resources ∪ locked ∪ auto rules) —
  // allow_all never selects services, so no allow-all branch here; the
  // auto-rule title explains why forget may refuse on a rule-matched row
  const explicit = new Set([...(tc.resources || []), ...(tc.locked || [])]);
  const tbody = h("tbody");
  const count = h("span", { class: "hint" });
  const theadRow = h("tr", {}); // rebuilt per render — column visibility can change

  const renderRows = () => {
    const cols = svcCols();
    const span = 1 + SVC_COLS.filter(([k]) => cols[k]).length;
    // fresh read, same reason as renderPeers — the search box calls renderRows
    const filter = state.svcFilter[name] || "";
    const matches = (svc) =>
      !filter ||
      (svc.name || "").toLowerCase().includes(filter) ||
      (svc.display_name || "").toLowerCase().includes(filter);
    theadRow.replaceChildren(
      h("th", {}),
      ...SVC_COLS.filter(([k]) => cols[k]).map(([, label]) =>
        h("th", {}, label),
      ),
    );
    tbody.replaceChildren();
    const hit = services.filter(matches);
    const hitSel = hit.filter((x) => x.selected);
    const hitRest = hit.filter((x) => !x.selected);

    for (const svc of [...hitSel, ...hitRest]) {
      if (hitSel.length && hitRest.length) {
        if (svc === hitSel[0])
          tbody.append(sectionRow(span, `selected · ${hitSel.length}`));
        if (svc === hitRest[0])
          tbody.append(sectionRow(span, `not selected · ${hitRest.length}`));
      }
      const box = locked.has(svc.name)
        ? h("input", {
            type: "checkbox",
            checked: true,
            disabled: true,
            title: "locked — unlock to unselect",
            "aria-label": "select " + svc.name,
          })
        : h("input", {
            type: "checkbox",
            "aria-label": "select " + svc.name,
            ...(svc.selected ? { checked: true } : {}),
            ...(svc.selected && !explicit.has(svc.name)
              ? {
                  title:
                    "auto-selected by a rule — remove it under Settings → auto select",
                }
              : {}),
            onchange: (e) => togglePeer(name, svc.name, e.target.checked),
          });
      const cell = h("td", {}, box);
      lockCell(cell, name, svc.name, locked.has(svc.name));
      testCell(cell, svcHost(svc, s, tc), svcPort(svc));
      const row = h("tr", {}, cell);
      if (cols.name) row.append(h("td", {}, svc.name || "(unnamed)"));
      if (cols.display) row.append(h("td", {}, svc.display_name || "—"));
      if (cols.vip) row.append(h("td", {}, (svc.vips || []).join(", ") || "—"));
      if (cols.ports)
        row.append(
          h(
            "td",
            { class: "cell-chips" },
            ...((svc.ports || []).length
              ? svc.ports.map((p) =>
                  /^(tcp|udp):/.test(p) ? ruleChip(tc, name, p) : p,
                )
              : ["—"]),
          ),
        );
      tbody.append(row);
    }

    if (!hit.length) {
      const note = tp
        ? services.length
          ? "no services match the filter"
          : "no advertised services visible — service visibility is ACL-gated on the tailnet"
        : "services unavailable";
      tbody.append(
        h("tr", {}, h("td", { colspan: "" + span, class: "empty" }, note)),
      );
    }
    const sel = services.filter((x) => x.selected).length;
    count.textContent = `${hit.length} shown · ${sel} selected`;
  };

  const search = h("input", {
    class: "search",
    placeholder: "filter by name or display name",
    spellcheck: "false",
    value: state.svcFilter[name] || "",
    "aria-label": "filter services",
    oninput: (e) => {
      state.svcFilter[name] = e.target.value.trim().toLowerCase();
      renderRows(); // rows only — the input keeps focus
    },
  });

  root.append(
    blanketBar(name),
    h(
      "div",
      { class: "toolbar" },
      search,
      h(
        "details",
        { class: "cols" },
        h("summary", { class: "btn btn--small" }, "columns"),
        h(
          "div",
          { class: "cols__menu" },
          ...SVC_COLS.map(([k, label]) =>
            h(
              "label",
              { class: "switch" },
              h("input", {
                type: "checkbox",
                ...(svcCols()[k] ? { checked: true } : {}),
                onchange: (e) => {
                  setSvcCol(k, e.target.checked);
                  renderRows(); // rows + header only — the menu stays open
                },
              }),
              " " + label,
            ),
          ),
        ),
      ),
      h(
        "button",
        {
          class: "btn btn--small",
          type: "button",
          disabled: !services.length,
          title:
            "select every advertised service on this tailnet, filter ignored; a one-time snapshot — turns All hosts off",
          onclick: () => selectAll(name, services.map((x) => x.name)),
        },
        `select all ${services.length}`,
      ),
      h(
        "button",
        {
          class: "btn btn--small",
          type: "button",
          title: "unselect every unlocked peer and service on this tailnet (locked essentials are kept)",
          onclick: () => clearSelections(name),
        },
        "clear all",
      ),
      count,
    ),
  );
  root.append(
    h(
      "p",
      { class: "hint" },
      "ports are what the service advertises — services are never port-probed",
    ),
  );

  if (state.peerErr[name]) {
    root.append(h("div", { class: "msg msg--error" }, state.peerErr[name]));
  }
  if (!s || s.state === "NeedsLogin" || s.state === "parked") {
    root.append(
      h(
        "p",
        { class: "hint" },
        "the node is not Running yet — services appear after login",
      ),
    );
  }

  root.append(
    h(
      "div",
      { class: "table-wrap" },
      h("table", {}, h("thead", {}, theadRow), tbody),
    ),
  );

  renderRows();
}

// --- settings -----------------------------------------------------------------

function posturePreview(name) {
  const entry = state.posturePreviews[name];
  const panel = h("section", { class: "panel", id: "posture-preview" },
    h("h2", {}, "Local posture preview — not confirmation of delivery"),
    h("p", { class: "hint" }, "Collected only on request, even with reporting off. Previewing does not enable reporting or upload these identifiers. Fleet matching and last delivery must be checked in the Tailscale admin console."),
    h("button", {
      class: "btn",
      type: "button",
      disabled: entry?.loading,
      onclick: () => previewPosture(name),
    }, entry?.loading ? "Collecting…" : entry ? "Refresh posture preview" : "Preview posture data"),
  );
  if (!entry) return panel;
  const result = h("div", { role: "status", "aria-live": "polite" });
  if (entry.error) result.append(msgEl({ kind: "error", text: entry.error }));
  if (entry.data) {
    const p = entry.data;
    result.append(
      h("p", { class: "hint" }, `Snapshot collected ${p.collected_at}. Refresh to check for changes.`),
      infoRow("Configured", p.configured ? "On" : "Off"),
      infoRow("Node state", p.node_state || "starting"),
      infoRow("Node preference", p.applied === null ? "Unavailable — not confirmed" : p.applied ? "On" : "Off"),
    );
    if (p.prefs_error) result.append(msgEl({ kind: "error", text: p.prefs_error }));
    if (p.applied !== null && p.applied !== p.configured) {
      result.append(msgEl({ kind: "error", text: "Configured and node preferences differ — the requested setting is not applied." }));
    }
    result.append(
      infoRow("Serial numbers", p.serial_numbers?.length ? p.serial_numbers.join(", ") : "None available"),
      infoRow("MAC addresses", p.mac_addresses?.length ? p.mac_addresses.join(", ") : "None available"),
      h("p", { class: "hint" }, "MAC addresses are candidates: upstream includes them only when requested by the control plane. Serial numbers come from the upstream SMBIOS collector. No keys, tokens or full node preferences are included."),
    );
    if (p.serial_error) result.append(msgEl({ kind: "error", text: `Serial collection: ${p.serial_error}` }));
    if (p.mac_error) result.append(msgEl({ kind: "error", text: `MAC collection: ${p.mac_error}` }));
  }
  panel.append(result);
  return panel;
}

function renderSettings(root, name, s, tc) {
  const locked = new Set(tc.locked || []);
  const resources = [...new Set([...(tc.resources || []), ...(tc.locked || [])])];

  root.append(
    h("h3", { class: "section" }, "identity"),
    fieldRow(
      "domain",
      textInput(domainOf(tc), { class: "input" }),
      (e) => {
        const input = e.target
          .closest(".field__control")
          .querySelector("input");
        setDomain(name, input.value);
      },
      {
        note: "friendly DNS suffix — my-server.<domain> resolves alongside the MagicDNS name",
      },
    ),
    fieldRow(
      "hostname",
      textInput(s?.hostname || hostnameOf(tc), { class: "input" }),
      (e) => {
        const input = e.target
          .closest(".field__control")
          .querySelector("input");
        setHostname(name, input.value);
      },
      {
        note: "node name in the tailnet; applying it restarts this tailnet — no re-login",
      },
    ),
    fieldRow(
      "auth key",
      textInput("", {
        class: "input",
        type: "password",
        placeholder: "tskey-auth-… — paste to store; never shown again",
      }),
      (e) => {
        const input = e.target
          .closest(".field__control")
          .querySelector("input");
        setAuthKey(name, input.value);
        input.value = "";
      },
      {
        note: "tagged-device enrollment — the node joins without a browser; the key stays server-side",
      },
    ),
    h(
      "div",
      { class: "field" },
      h("span", { class: "field__label" }, "suffix"),
      h(
        "div",
        { class: "field__control" },
        h(
          "span",
          { class: "field__value" },
          s?.suffix || "(detected when Running)",
        ),
        h(
          "label",
          { class: "switch" },
          h("input", {
            type: "checkbox",
            ...(tc.native_dns ? { checked: true } : {}),
            onchange: (e) => setNativeDNS(name, e.target.checked),
          }),
          " native MagicDNS name in hosts block",
        ),
        h(
          "label",
          {
            class: "switch",
            title:
              "host entries are bare names by default; a name two tailnets share is qualified automatically — this forces the .<domain> suffix always",
          },
          h("input", {
            type: "checkbox",
            ...(tc.domain_hosts ? { checked: true } : {}),
            onchange: (e) => setDomainHosts(name, e.target.checked),
          }),
          " domain suffix on host entries",
        ),
      ),
    ),
    infoRow("node ip", s?.assigned_ip),
    h(
      "div",
      { class: "field" },
      h("span", { class: "field__label" }, "device posture"),
      h(
        "label",
        { class: "switch" },
        h("input", {
          type: "checkbox",
          checked: tc.report_posture === true,
          "aria-describedby": "posture-note",
          onchange: async (e) => {
            const input = e.currentTarget;
            const on = input.checked;
            input.disabled = true;
            try {
              if (!await setReportPosture(name, on)) input.checked = !on;
            } finally {
              input.disabled = false;
            }
          },
        }),
        "Report device posture",
      ),
      h(
        "p",
        { class: "hint", id: "posture-note" },
        "Off by default. Shares this host's hardware identifiers with this tailnet for Fleet/CrowdStrike matching. Changes restart only this node; login is kept. Requires Device Identity Collection and the integration in the tailnet admin console. Turning off stops reporting, but does not erase previously collected attributes.",
      ),
    ),
    posturePreview(name),
  );

  root.append(
    h("h3", { class: "section" }, "selection"),
    h(
      "div",
      { class: "field" },
      h("span", { class: "field__label" }, "all hosts"),
      h(
        "label",
        { class: "switch" },
        h("input", {
          type: "checkbox",
          ...(tc.allow_all ? { checked: true } : {}),
          onchange: (e) => setAllowAll(name, e.target.checked),
        }),
        " select every non-Mullvad peer",
      ),
    ),
    h(
      "div",
      { class: "field" },
      h("span", { class: "field__label" }, "resources"),
      resources.length
        ? h(
            "div",
            { class: "chips" },
          ...resources.map((r) =>
            locked.has(r)
              ? h(
                  "span",
                  {
                    class: "chip chip--locked",
                    title: "locked essential — unlock on the Peers or Services tab",
                  },
                  "🔒 ",
                  r,
                )
              : h(
                  "span",
                  { class: "chip" },
                  r,
                  h(
                    "button",
                    {
                      class: "chip__x",
                      type: "button",
                      title: "stop exposing " + r,
                      onclick: () => forgetPeer(name, r),
                    },
                    "×",
                  ),
                ),
          ),
          )
        : h(
            "span",
            { class: "field__value" },
            "none — select peers on the Peers tab",
          ),
    ),
    h(
      "div",
      { class: "field" },
      h("span", { class: "field__label" }, "auto select"),
      (tc.auto_select || []).length
        ? h(
            "div",
            { class: "chips" },
            ...tc.auto_select.map((rule) =>
              h(
                "span",
                { class: "chip" },
                rule,
                h(
                  "button",
                  {
                    class: "chip__x",
                    type: "button",
                    title: "remove rule " + rule,
                    onclick: () => removeAutoRule(name, rule),
                  },
                  "×",
                ),
              ),
            ),
          )
        : h(
            "span",
            { class: "field__value" },
            "no rules — tag:<glob>, host:<glob>, svc:<glob>, or tcp:<port>",
          ),
    ),
    fieldRow(
      "add rule",
      textInput("", {
        class: "input",
        placeholder: "tag:pam*, host:web-*, svc:prod-*, or tcp:3306",
        list: `tsm-rules-${slug(name)}`,
      }),
      (e) => {
        const input = e.target
          .closest(".field__control")
          .querySelector("input");
        const rule = input.value.trim();
        if (rule) {
          addAutoRule(name, rule);
          input.value = "";
        }
      },
      {
        note: "auto rules select without listing: tag:glob grabs peers carrying a matching ACL tag and the services they host, host:glob grabs peers by name, svc:glob grabs services by label, tcp:port grabs every service advertising that port (mysql = tcp:3306) — matches land live as peers, tags and services change, and clear-all removes the rules too",
      },
    ),
    h(
      "datalist",
      { id: `tsm-rules-${slug(name)}` },
      ...ruleSuggestions(name, tc).map((s) => h("option", { value: s })),
    ),
  );

  root.append(
    h("h3", { class: "section" }, "routing"),
    fieldRow(
      "cidr",
      textInput(s?.cidr || tc.cidr, { class: "input" }),
      (e) => {
        const input = e.target
          .closest(".field__control")
          .querySelector("input");
        setCIDR(name, input.value);
      },
      {
        note: "synthetic range inside 198.18.0.0/15, no overlap with other tailnets",
      },
    ),
    fieldRow(
      "tun",
      textInput(tc.tun, { class: "input" }),
      (e) => {
        const input = e.target
          .closest(".field__control")
          .querySelector("input");
        setTUN(name, input.value);
      },
      { note: "TUN device name, 1-15 chars" },
    ),
    h(
      "p",
      { class: "hint" },
      "cidr and tun are structural: applying them stops and restarts this tailnet — node state is kept, so no new login.",
    ),
  );

  root.append(
    h("h3", { class: "section" }, "maintenance"),
    h(
      "div",
      { class: "field" },
      h("span", { class: "field__label" }, "tailnet"),
      h(
        "div",
        { class: "field__control" },
        enabledButton(name),
        h("span", { class: "hint" }, tc.enabled === false
          ? "Disabled — node stopped; identity and login are kept unless reset."
          : "Enabled — disabling stops the node but keeps its identity and login."),
      ),
    ),
    h(
      "div",
      { class: "field" },
      h("span", { class: "field__label" }, "restart"),
      h(
        "div",
        { class: "field__control" },
        h(
          "button",
          {
            class: "btn",
            type: "button",
            onclick: () => restartTailnet(name),
          },
          "restart tailnet",
        ),
        h(
          "span",
          { class: "hint" },
          "stop and start this node in place — state and login are kept; use it if a network outage left it dark",
        ),
      ),
    ),
  );

  root.append(
    h("h3", { class: "section section--danger" }, "danger zone"),
    h(
      "div",
      { class: "field" },
      h("div", { class: "field__control" },
        h("button", {
          class: "btn btn--danger",
          type: "button",
          disabled: locked.size > 0,
          title: locked.size > 0 ? "Unlock selections before resetting identity" : "Fresh enrollment required",
          onclick: async (e) => {
            const button = e.currentTarget;
            button.disabled = true;
            try {
              await resetIdentity(name);
            } finally {
              button.disabled = false;
            }
          },
        }, "Reset identity"),
        h("span", { class: "hint" }, "Deletes the local identity and saved enrollment key; keeps selections and peer pins. Leaves this tailnet disabled for a fresh login. The old device remains in the Tailscale admin console."),
      ),
    ),
    h(
      "div",
      { class: "field" },
      h(
        "div",
        { class: "field__control" },
        h(
          "button",
          {
            class: "btn btn--danger",
            type: "button",
            onclick: () => removeTailnet(name),
          },
          "Delete tailnet",
        ),
        h(
          "span",
          { class: "hint" },
          "Permanently purges local keys, saved login, selections and settings. Re-adding requires fresh authentication. Use Disable to keep them.",
        ),
      ),
    ),
  );
}
