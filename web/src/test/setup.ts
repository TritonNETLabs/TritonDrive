import "@testing-library/jest-dom/vitest";
import { afterEach, vi } from "vitest";
import { cleanup } from "@testing-library/react";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  window.location.hash = "";
  window.localStorage.clear();
  document.documentElement.removeAttribute("data-theme");
  document.body.style.overflow = "";
});
