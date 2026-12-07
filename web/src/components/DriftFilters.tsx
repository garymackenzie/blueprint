import { X } from "lucide-react";
import { LAYERS } from "../lib/api";
import { type DriftFilter, type Facets, LAYER_PARAMS, STATES } from "../lib/drift";
import { Chip } from "./Ui";

// The filter bar (ADR-0027). It edits the page's URL, so a filtered view
// is a link someone else can open. Group and label values come from the
// fleet's reports: they are cluster data, rendered as text.

/** Group chips shown; the facets come most targets first. */
const MAX_GROUP_CHIPS = 24;

/** Edits to the URL's search parameters. */
export type ParamEdit = (sp: URLSearchParams) => void;

const select = "rounded-lg bg-white/5 px-2.5 py-1.5 text-xs text-slate-200 ring-1 ring-inset ring-white/10 focus:outline-none focus:ring-sky-400/50";

function toggleValue(name: string, value: string): ParamEdit {
  return (sp) => {
    const all = sp.getAll(name);
    sp.delete(name);
    for (const v of all) if (v !== value) sp.append(name, v);
    if (!all.includes(value)) sp.append(name, value);
  };
}

function setValue(name: string, value: string): ParamEdit {
  return (sp) => (value ? sp.set(name, value) : sp.delete(name));
}

export function DriftFilters({ filter, by, facets, edit }: { filter: DriftFilter; by: string; facets?: Facets; edit: (e: ParamEdit) => void }) {
  const groups = facets?.groups ?? [];
  const labelKeys = (facets?.labels ?? []).map((l) => l.key);
  // Chips for picked groups and labels the facets no longer list stay
  // visible, so they can be cleared.
  const groupNames = [...new Set([...groups.slice(0, MAX_GROUP_CHIPS).map((g) => g.name), ...filter.groups])];
  const active = filter.groups.length + filter.labels.length + (filter.layer ? 1 : 0) + (filter.state ? 1 : 0) + (filter.stale ? 1 : 0) + (filter.invalid ? 1 : 0) + (filter.fingerprint ? 1 : 0);
  return (
    <div className="card space-y-3 p-4">
      <div className="flex flex-wrap items-center gap-2">
        <label className="flex items-center gap-2 text-xs text-slate-400">
          Rows
          <select aria-label="Rows" className={select} value={by} onChange={(e) => edit(setValue("by", e.target.value === "group" ? "" : e.target.value))}>
            <option value="group">Desired-state group</option>
            {labelKeys.map((k) => (
              <option key={k} value={`label:${k}`}>
                Label: {k}
              </option>
            ))}
            {by.startsWith("label:") && !labelKeys.includes(by.slice(6)) && <option value={by}>Label: {by.slice(6)}</option>}
            <option value="none">Whole fleet</option>
          </select>
        </label>
        <select aria-label="Layer" className={select} value={filter.layer} onChange={(e) => edit(setValue("layer", e.target.value))}>
          <option value="">All layers</option>
          {Object.entries(LAYER_PARAMS).map(([n, p]) => (
            <option key={p} value={p}>
              {LAYERS[Number(n)]}
            </option>
          ))}
        </select>
        <select aria-label="State" className={select} value={filter.state} onChange={(e) => edit(setValue("state", e.target.value))}>
          <option value="">Any state</option>
          {STATES.map((s) => (
            <option key={s} value={s}>
              {s}
            </option>
          ))}
        </select>
        <Chip active={filter.stale} onClick={() => edit(setValue("stale", filter.stale ? "" : "true"))}>
          Stale
        </Chip>
        <Chip active={filter.invalid} onClick={() => edit(setValue("status", filter.invalid ? "" : "desired-invalid"))}>
          Invalid
        </Chip>
        {active > 0 && (
          <button
            type="button"
            className="ml-auto inline-flex items-center gap-1 text-xs text-slate-400 hover:text-white"
            onClick={() => edit((sp) => ["group", "label", "layer", "state", "stale", "status", "fingerprint"].forEach((k) => sp.delete(k)))}
          >
            <X className="h-3.5 w-3.5" /> Clear filters
          </button>
        )}
      </div>
      {groupNames.length > 0 && (
        <div className="flex flex-wrap items-center gap-1.5" aria-label="Groups">
          <span className="mr-1 text-[11px] uppercase tracking-wider text-slate-500">Groups</span>
          {groupNames.map((g) => {
            const f = groups.find((x) => x.name === g);
            return (
              <Chip key={g} active={filter.groups.includes(g)} onClick={() => edit(toggleValue("group", g))}>
                {g}
                {f && <span className="num text-slate-500">{f.drifted}/{f.targets}</span>}
              </Chip>
            );
          })}
        </div>
      )}
      {(facets?.labels.length || filter.labels.length) ? (
        <div className="flex flex-wrap items-center gap-1.5" aria-label="Labels">
          <span className="mr-1 text-[11px] uppercase tracking-wider text-slate-500">Labels</span>
          {filter.labels.map((l) => (
            <Chip key={l} active onClick={() => edit(toggleValue("label", l))}>
              {l}
              <X className="h-3 w-3" />
            </Chip>
          ))}
          {!!facets?.labels.length && (
            <select aria-label="Add a label" className={select} value="" onChange={(e) => e.target.value && edit(toggleValue("label", e.target.value))}>
              <option value="">Add a label…</option>
              {facets.labels.map((f) => (
                <optgroup key={f.key} label={f.key}>
                  {f.values
                    .filter((v) => !filter.labels.includes(`${f.key}=${v.value}`))
                    .map((v) => (
                      <option key={v.value} value={`${f.key}=${v.value}`}>
                        {f.key}={v.value} ({v.targets})
                      </option>
                    ))}
                </optgroup>
              ))}
            </select>
          )}
        </div>
      ) : null}
      {facets?.truncated && <p className="text-xs text-slate-500">Only the most common groups and labels are listed.</p>}
      {/* Fingerprints arrive with #34: the chip shows once the API sends them. */}
      {facets?.fingerprints && filter.fingerprint && (
        <div className="flex items-center gap-1.5">
          <Chip active onClick={() => edit(setValue("fingerprint", ""))}>
            Fingerprint {filter.fingerprint.slice(0, 12)}
          </Chip>
        </div>
      )}
    </div>
  );
}
