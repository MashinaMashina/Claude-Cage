import assert from "node:assert/strict";
import test from "node:test";
import { nativeChooserDesktops, nativeChooserMatches } from "./desktop-file-routing.mjs";

const codex = "0123456789abcdef01234567";
const other = "fedcba9876543210fedcba98";
const pane = "aaaaaaaaaaaaaaaaaaaaaaaa";
const chooser = (desktop, extra = {}) => ({ id: `req-${desktop || "none"}`, desktop, multiple: false, ...extra });

test("visible plugin desktop app answers only its own reported running instance", () => {
  const desktops = nativeChooserDesktops({
    managementPage: "plugin-view", desktopOpen: true,
    pluginDesktopOpen: true, pluginKey: "codex/codex", pluginInstance: { key: "codex/codex", id: codex },
  });
  assert.deepEqual(desktops, [codex]);
  assert.equal(nativeChooserMatches(chooser(codex), desktops), true);
  assert.equal(nativeChooserMatches(chooser(other), desktops), false, "another plugin instance");
  assert.equal(nativeChooserMatches(chooser("default"), desktops), false, "hidden default Desktop");
  assert.equal(nativeChooserMatches(chooser(undefined), desktops), false, "untagged default Desktop");
  assert.equal(nativeChooserMatches(chooser(pane), desktops), false, "hidden numbered Desktop");
});

test("plugin desktop app without a verified running instance answers nothing", () => {
  const base = { managementPage: "plugin-view", pluginDesktopOpen: true, pluginKey: "codex/codex" };
  assert.equal(nativeChooserDesktops({ ...base, pluginInstance: null }), null);
  assert.equal(nativeChooserDesktops({ ...base, pluginInstance: { key: "codex/codex", id: "" } }), null);
  // An instance reported by a different application page is not this one's.
  assert.equal(nativeChooserDesktops({ ...base, pluginInstance: { key: "antigravity/antigravity", id: other } }), null);
});

test("hidden views answer nothing", () => {
  const plugin = { managementPage: "plugin-view", pluginDesktopOpen: true, pluginKey: "codex/codex", pluginInstance: { key: "codex/codex", id: codex } };
  for (const hidden of [{ settingsOpen: true }, { storageRecovery: true }, { windowVisible: false }]) {
    assert.equal(nativeChooserDesktops({ ...plugin, ...hidden }), null);
    assert.equal(nativeChooserDesktops({ desktopOpen: true, ...hidden }), null);
  }
  // Another management page or a plugin web view hides every Desktop.
  assert.equal(nativeChooserDesktops({ desktopOpen: true, managementPage: "plugin-view" }), null);
  assert.equal(nativeChooserDesktops({ desktopOpen: true, managementPage: "claude-accounts" }), null);
  assert.equal(nativeChooserDesktops({ desktopOpen: false }), null);
  assert.equal(nativeChooserMatches(chooser(codex), null), false);
});

test("default and numbered Desktop views keep answering their own choosers", () => {
  const defaults = nativeChooserDesktops({ desktopOpen: true });
  assert.deepEqual(defaults, ["default"]);
  assert.equal(nativeChooserMatches(chooser("default"), defaults), true);
  assert.equal(nativeChooserMatches(chooser(undefined), defaults), true);
  assert.equal(nativeChooserMatches(chooser(codex), defaults), false, "plugin chooser while default Desktop is shown");

  const panes = nativeChooserDesktops({ desktopOpen: true, accountPaneIDs: [pane, other] });
  assert.deepEqual(panes, [pane, other]);
  assert.equal(nativeChooserMatches(chooser(pane), panes), true);
  assert.equal(nativeChooserMatches(chooser(other), panes), true);
  assert.equal(nativeChooserMatches(chooser("default"), panes), false, "default Desktop hidden behind panes");
  assert.equal(nativeChooserMatches(chooser(codex), panes), false, "plugin chooser while panes are shown");
});
