import { useCallback, useEffect, useState } from "react";

export type Theme = "system" | "light" | "dark";

const key = "tritondrive.theme";

/** storedTheme reads the saved choice; storage may be unavailable. */
export function storedTheme(): Theme {
  try {
    const v = window.localStorage.getItem(key);
    if (v === "light" || v === "dark") return v;
  } catch {
    /* private mode or blocked storage: follow the system */
  }
  return "system";
}

/** applyTheme sets data-theme on <html>; "system" removes it. */
export function applyTheme(t: Theme): void {
  const root = document.documentElement;
  if (t === "system") root.removeAttribute("data-theme");
  else root.setAttribute("data-theme", t);
}

/** useTheme is the current theme and a setter that applies and saves it. */
export function useTheme(): [Theme, (t: Theme) => void] {
  const [theme, set] = useState<Theme>(storedTheme);
  useEffect(() => applyTheme(theme), [theme]);
  const update = useCallback((t: Theme) => {
    try {
      if (t === "system") window.localStorage.removeItem(key);
      else window.localStorage.setItem(key, t);
    } catch {
      /* the choice still applies to this visit */
    }
    set(t);
  }, []);
  return [theme, update];
}
