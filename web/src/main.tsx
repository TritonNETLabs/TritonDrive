import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import "@fontsource-variable/inter/wght.css";
import { App } from "./App";
import { ToastProvider } from "./components";
import { applyTheme, storedTheme } from "./theme";
import "./styles.css";

// Apply the saved theme before the first paint, so there is no flash.
applyTheme(storedTheme());

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <ToastProvider>
      <App />
    </ToastProvider>
  </StrictMode>,
);
