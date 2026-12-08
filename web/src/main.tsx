import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "@fontsource-variable/inter/wght.css";
import { App } from "./App";
import { ToastProvider } from "./components";
import { PublicLinkPage, linkCode } from "./pages/PublicLink";
import { applyTheme, storedTheme } from "./theme";
import "./styles.css";

// Apply the saved theme before the first paint, so there is no flash.
applyTheme(storedTheme());

// A public link's address, /l/{code}, shows what it opens, with no
// sign-in (ADR-0061).
const code = linkCode(window.location.pathname);

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <ToastProvider>{code ? <PublicLinkPage code={code} /> : <App />}</ToastProvider>
  </StrictMode>,
);
