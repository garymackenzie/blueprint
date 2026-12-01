import { useIsFetching } from "@tanstack/react-query";
import { useEffect, useState } from "react";

/** "Live" with a pulse that flashes on each refresh. */
export function LiveIndicator({ updatedAt }: { updatedAt: number }) {
  const fetching = useIsFetching() > 0;
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  const secs = updatedAt ? Math.max(0, Math.round((now - updatedAt) / 1000)) : 0;
  return (
    <span className="inline-flex items-center gap-2 rounded-full bg-white/5 px-3 py-1 text-xs text-slate-400 ring-1 ring-white/10">
      <span className="relative inline-flex h-2 w-2">
        <span className={`absolute inline-flex h-full w-full rounded-full bg-emerald-400 ${fetching ? "animate-ping" : "opacity-0"}`} />
        <span className="relative inline-flex h-2 w-2 rounded-full bg-emerald-400" />
      </span>
      Live{updatedAt ? ` · updated ${secs}s ago` : ""}
    </span>
  );
}
