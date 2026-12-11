// Walks a browser through the demo node and saves a screenshot for each
// moment of the GIF, with how long it shows, in /work/frames.

import { chromium } from "playwright";
import { mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";

const base = process.env.DEMO_URL ?? "http://nas.local:8080";
const out = "/work/frames";
const admin = JSON.parse(readFileSync("/work/admin.json", "utf8"));

rmSync(out, { recursive: true, force: true });
mkdirSync(out, { recursive: true });

const browser = await chromium.launch();
const context = await browser.newContext({ viewport: { width: 1280, height: 800 }, colorScheme: "light" });
const page = await context.newPage();
const frames = [];

// show keeps what is on screen for ms.
async function show(ms) {
  await page.mouse.move(1279, 400);
  await page.waitForLoadState("networkidle");
  await page.waitForTimeout(350);
  const file = `${String(frames.length).padStart(3, "0")}.png`;
  await page.screenshot({ path: `${out}/${file}` });
  frames.push({ file, ms });
}

// typeSlowly types text a few characters a frame, as a person would.
async function typeSlowly(locator, text) {
  await locator.click();
  for (let i = 0; i < text.length; i += 3) {
    await locator.pressSequentially(text.slice(i, i + 3));
    const file = `${String(frames.length).padStart(3, "0")}.png`;
    await page.screenshot({ path: `${out}/${file}` });
    frames.push({ file, ms: 120 });
  }
}

async function go(label) {
  await page.locator("nav.nav").getByText(label, { exact: true }).click();
}

// Sign in.
await page.goto(base);
await page.getByLabel("User name").waitFor();
await show(1200);
await typeSlowly(page.getByLabel("User name"), admin.username);
await typeSlowly(page.getByLabel("Password"), admin.password);
await show(500);
await page.getByRole("button", { name: "Sign in", exact: true }).click();
await page.locator("nav.nav").waitFor();

// The overview.
await show(3200);

// Cloud accounts, and the kinds of account you can add.
await go("Cloud accounts");
await show(2600);
await page.getByRole("button", { name: "Add account" }).first().click();
await show(2800);
await page.getByRole("button", { name: "Close" }).click();

// The storage pool and its protection choices.
await go("Storage pool");
await show(2400);
await page.getByText("Redundancy profiles", { exact: true }).evaluate((e) => e.closest(".card").scrollIntoView({ block: "center" }));
await show(2800);

// Volumes, and making one.
await go("Volumes");
await show(2200);
await page.getByRole("button", { name: "Create volume" }).first().click();
await page.getByRole("dialog").waitFor();
await typeSlowly(page.getByRole("dialog").getByLabel("Name"), "music");
await page.getByRole("dialog").getByText("Parity", { exact: true }).click();
await show(2400);
await page.getByRole("dialog").getByRole("button", { name: "Create volume" }).click();
await page.getByRole("dialog").waitFor({ state: "detached" });
await show(1800);
await page.getByRole("button", { name: "Dismiss" }).click();

// Browsing pictures, as a grid, and looking at one.
await page.locator(".card", { hasText: "photos" }).getByText("Browse").click();
await page.getByText("2026", { exact: true }).first().click();
await page.getByRole("button", { name: "Grid" }).click();
await show(3000);
await page.getByText("harbour-dawn.jpg").first().click();
await show(2600);
await page.keyboard.press("Escape");

// Shares, and how to connect to one.
await go("Shares & users");
await show(2400);
await page.locator(".card", { hasText: "family-photos" }).getByText("How to connect").click();
await show(3400);
await page.mouse.move(640, 500);
await page.mouse.wheel(0, 900);
await show(3000);
await page.getByRole("button", { name: "Close" }).click();

// Public links and the activity log.
await go("Public links");
await show(2200);
await go("Activity log");
await show(2400);

// Dark mode.
const theme = page.getByRole("button", { name: /^Theme:/ });
for (let i = 0; i < 3 && (await page.evaluate(() => document.documentElement.dataset.theme)) !== "dark"; i++) {
  await theme.click();
}
await go("Overview");
await show(2600);
await go("Volumes");
await page.locator(".card", { hasText: "photos" }).getByText("Browse").click();
await page.getByText("2026", { exact: true }).first().click();
await show(3000);

writeFileSync(`${out}/frames.json`, JSON.stringify(frames, null, 2));
await browser.close();
console.log(`${frames.length} frames, ${frames.reduce((t, f) => t + f.ms, 0) / 1000} s`);
