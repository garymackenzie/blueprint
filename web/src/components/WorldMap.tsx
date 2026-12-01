import { geoGraticule10, geoNaturalEarth1, geoPath } from "d3-geo";
import { useMemo, useState } from "react";
import { useNavigate } from "react-router";
import { feature } from "topojson-client";
import type { GeometryCollection, Topology } from "topojson-specification";
import world from "world-atlas/countries-110m.json";
import type { Site } from "../lib/api";
import { statusColor } from "./Status";

const W = 960;
const H = 470;

const projection = geoNaturalEarth1().fitExtent(
  [
    [8, 8],
    [W - 8, H - 8],
  ],
  { type: "Sphere" },
);
const path = geoPath(projection);
const topo = world as unknown as Topology<{ countries: GeometryCollection }>;
const land = feature(topo, topo.objects.countries);
const landPaths = land.features.map((f) => path(f) ?? "");
const graticule = path(geoGraticule10()) ?? "";
const sphere = path({ type: "Sphere" }) ?? "";

const order = { online: 0, unknown: 1, degraded: 2, offline: 3 } as const;

/** The fleet on a world map: one dot per site with a location (its lat/lon
 * labels), coloured by status; problems drawn on top and pulsing. No map
 * tiles or third-party hosts: the outline is bundled. */
export function WorldMap({ sites }: { sites: Site[] }) {
  const navigate = useNavigate();
  const [hover, setHover] = useState<{ site: Site; x: number; y: number } | null>(null);
  const dots = useMemo(
    () =>
      [...sites]
        .sort((a, b) => order[a.status] - order[b.status])
        .map((s) => {
          const p = projection([s.location!.lon, s.location!.lat]);
          return p ? { s, x: p[0], y: p[1] } : null;
        })
        .filter((d): d is { s: Site; x: number; y: number } => d !== null),
    [sites],
  );
  return (
    <div className="relative">
      <svg viewBox={`0 0 ${W} ${H}`} className="h-auto w-full select-none" role="img" aria-label="Map of sites">
        <defs>
          <radialGradient id="ocean" cx="50%" cy="40%" r="75%">
            <stop offset="0%" stopColor="#0f1b33" />
            <stop offset="100%" stopColor="#090f1f" />
          </radialGradient>
        </defs>
        <path d={sphere} fill="url(#ocean)" stroke="rgb(255 255 255 / 0.06)" />
        <path d={graticule} fill="none" stroke="rgb(255 255 255 / 0.04)" strokeWidth={0.6} />
        {landPaths.map((d, i) => (
          <path key={i} d={d} fill="#22314f" stroke="#33466e" strokeWidth={0.6} />
        ))}
        {dots.map(({ s, x, y }) => {
          const c = statusColor[s.status];
          const single = dots.length === 1; // a site's own page: always mark it
          const problem = single || s.status === "offline" || s.status === "degraded";
          return (
            <g
              key={`${s.fleet}/${s.site}`}
              className="cursor-pointer"
              onMouseEnter={() => setHover({ site: s, x, y })}
              onMouseLeave={() => setHover(null)}
              onClick={() => navigate(`/sites/${encodeURIComponent(s.fleet)}/${encodeURIComponent(s.site)}`)}
            >
              {problem && (
                <circle cx={x} cy={y} r={4} fill={c} opacity={0.5}>
                  <animate attributeName="r" from="4" to="14" dur="2s" repeatCount="indefinite" />
                  <animate attributeName="opacity" from="0.5" to="0" dur="2s" repeatCount="indefinite" />
                </circle>
              )}
              <circle cx={x} cy={y} r={single ? 6 : problem ? 4 : 3} fill={c} stroke="#0b1120" strokeWidth={1} />
            </g>
          );
        })}
      </svg>
      {hover && (
        <div
          className="pointer-events-none absolute z-10 -translate-x-1/2 -translate-y-full rounded-lg bg-ink-900/95 px-3 py-2 text-xs shadow-xl ring-1 ring-white/10"
          style={{ left: `${(hover.x / W) * 100}%`, top: `${(hover.y / H) * 100}%`, marginTop: -10 }}
        >
          <div className="font-medium text-white">{hover.site.site}</div>
          <div className="text-slate-400">
            {hover.site.fleet} · {hover.site.agents.online}/{hover.site.agents.total} agents online
          </div>
        </div>
      )}
    </div>
  );
}
