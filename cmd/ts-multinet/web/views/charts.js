// charts.js — the last hour of traffic (GET /metrics/history) as line charts.
//
// No chart library: the plot is an SVG stretched to whatever width it gets
// (non-scaling strokes keep the lines crisp) and every label is HTML, so text
// never stretches with it. A chart is built once and then updated in place on
// each poll — nothing is torn down, so the hover readout survives the refresh.

import { get } from "../api.js";
import { $, h, fmtBytes, pollHooks } from "./shared.js";

const HOUR = 3600; // the x axis always spans this, however little history exists yet

const fmtCount = (v) =>
  v >= 1000 ? (v / 1000).toFixed(1) + "k" : Number.isInteger(v) ? String(v) : v.toFixed(1);

// niceMax rounds a peak up to 1, 2 or 5 times a power of ten for the y axis.
function niceMax(v) {
  const pow = 10 ** Math.floor(Math.log10(v));
  return [1, 2, 5, 10].map((m) => m * pow).find((m) => v <= m);
}

// niceBytes is niceMax within the binary unit the label is printed in, so the
// axis reads "500.0 KiB/s" rather than 500 000 B/s as "488.3 KiB/s".
function niceBytes(v) {
  const unit = 1024 ** Math.floor(Math.log(v) / Math.log(1024));
  return niceMax(v / unit) * unit;
}

// Each series is [label, history field, colour]. per: the rate's unit in
// seconds (1 = per second, 60 = per minute); 0 marks a gauge, plotted as is.
const CHARTS = [
  { title: "throughput", per: 1, nice: niceBytes, fmt: (v) => fmtBytes(Math.round(v)) + "/s",
    series: [["out", "bytes_out", "accent"], ["in", "bytes_in", "ok"]] },
  { title: "packets", per: 1, fmt: (v) => fmtCount(v) + " pps",
    series: [["out", "packets_out", "accent"], ["in", "packets_in", "ok"]] },
  { title: "connections", per: 60, fmt: (v) => fmtCount(v) + "/min",
    series: [["opened", "opened", "accent"], ["failed", "failed", "err"]] },
  { title: "open connections", per: 0, fmt: fmtCount,
    series: [["open", "open", "accent"]] },
];

const svgEl = (tag, attrs) => {
  const el = document.createElementNS("http://www.w3.org/2000/svg", tag);
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, v);
  return el;
};

// rate turns per-step counts into a rate per `per` seconds, averaged over a
// trailing window of that length (never shorter than one step). Connections
// arrive a few per step: without the minute-long window the line is a comb.
function rate(counts, step, per) {
  if (!per) return counts;
  const w = Math.max(1, Math.round(per / step));
  let sum = 0;
  return counts.map((v, i) => {
    sum += v - (i >= w ? counts[i - w] : 0);
    return (sum * per) / (w * step);
  });
}

function makeChart(spec) {
  const lines = spec.series.map(([, , tone]) =>
    svgEl("polyline", { class: `chart__line chart__line--${tone}`, fill: "none", "vector-effect": "non-scaling-stroke" }));
  const cursor = svgEl("line", { class: "chart__cursor", y1: 0, y2: 100, "vector-effect": "non-scaling-stroke" });
  const svg = svgEl("svg", { class: "chart__svg", viewBox: "0 0 100 100", preserveAspectRatio: "none" });
  svg.append(...lines, cursor);
  const ymax = h("span", { class: "chart__ymax" });
  const legend = h("span", { class: "chart__legend" });
  const when = h("span", {}, "now");
  const plot = h("div", { class: "chart__plot" }, svg, ymax);

  let hist = null;
  let hover = null; // pointer position across the plot, 0..1; null when away

  function draw() {
    if (!hist) return;
    const slots = HOUR / hist.step_seconds;
    const n = hist[spec.series[0][1]].length;
    const vals = spec.series.map(([, key]) => rate(hist[key], hist.step_seconds, spec.per));
    const peak = Math.max(0, ...vals.flat());
    const max = peak ? (spec.nice || niceMax)(peak) : 1;
    const x = (i) => ((slots - n + i) / (slots - 1)) * 100; // newest step at the right edge
    lines.forEach((line, k) =>
      line.setAttribute("points", vals[k].map((v, i) => `${x(i).toFixed(2)},${(100 - (v / max) * 100).toFixed(2)}`).join(" ")));
    ymax.textContent = spec.fmt(max);

    // the readout follows the pointer; away from the data it shows the newest step
    let i = n - 1;
    let pinned = false;
    if (hover !== null) {
      const j = Math.round(hover * (slots - 1)) - (slots - n);
      if (j >= 0 && j < n) [i, pinned] = [j, true];
    }
    cursor.setAttribute("visibility", pinned ? "visible" : "hidden");
    if (pinned) {
      cursor.setAttribute("x1", x(i));
      cursor.setAttribute("x2", x(i));
    }
    legend.replaceChildren(...spec.series.map(([label, , tone], k) =>
      h("span", { class: `chart__key chart__key--${tone}` }, `${label} ${i >= 0 ? spec.fmt(vals[k][i]) : "—"}`)));
    when.textContent = pinned
      ? new Date(Date.parse(hist.end) - (n - 1 - i) * hist.step_seconds * 1000).toLocaleTimeString()
      : "now";
  }

  plot.addEventListener("mousemove", (e) => {
    const r = plot.getBoundingClientRect();
    hover = (e.clientX - r.left) / r.width;
    draw();
  });
  plot.addEventListener("mouseleave", () => {
    hover = null;
    draw();
  });

  return {
    el: h(
      "figure",
      { class: "chart" },
      h("figcaption", { class: "chart__head" }, h("span", { class: "chart__title" }, spec.title), legend),
      plot,
      h("div", { class: "chart__x" }, h("span", {}, "−60m"), h("span", {}, "−30m"), when),
    ),
    update(next) {
      hist = next;
      draw();
    },
  };
}

const built = new WeakMap(); // charts container -> its charts
const cache = {}; // tailnet ("" = all) -> last history, so a revisit paints at once

async function load(el) {
  const name = el.dataset.tailnet;
  try {
    cache[name] = await get("/metrics/history" + (name ? `?tailnet=${encodeURIComponent(name)}` : ""));
  } catch {
    return; // daemon unreachable, or nothing recorded for this tailnet yet: keep what is drawn
  }
  built.get(el)?.forEach((c) => c.update(cache[name]));
}

// runtimeCharts is the chart grid for one tailnet, or for every tailnet
// summed when name is empty. A view places it once; each poll refills it.
export function runtimeCharts(name = "") {
  const charts = CHARTS.map(makeChart);
  const el = h("div", { class: "charts", id: "runtime-charts", "data-tailnet": name }, ...charts.map((c) => c.el));
  built.set(el, charts);
  if (cache[name]) charts.forEach((c) => c.update(cache[name]));
  load(el); // don't wait for the next poll
  return el;
}

pollHooks.push(() => {
  const el = $("#runtime-charts");
  if (el) load(el);
});
