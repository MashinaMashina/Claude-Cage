import { useSyncExternalStore } from "react";
import languages from "../../internal/uilocale/languages.json";
import { setMessages, translate } from "./message-catalog.mjs";

export { languages, translate };
export const defaultLanguage = "zh-CN";
export const systemLanguage = "system";

const catalogs = import.meta.glob("./locales/*.json", { import: "default" });
const desktopCatalogs = import.meta.glob("../../internal/uilocale/*-desktop.json", { import: "default" });
const listeners = new Set();
let state = { language: systemLanguage, active: defaultLanguage };

function subscribe(listener) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

export function useInterfaceLanguage() {
  return useSyncExternalStore(subscribe, () => state);
}

export function activeInterfaceLanguage() {
  return state.active;
}

export async function prepareInterfaceLanguage(active) {
  if (active === defaultLanguage) return {};
  const load = catalogs[`./locales/${active}.json`];
  if (!load) throw new Error(translate("请选择支持的界面语言。"));
  const loadDesktop = desktopCatalogs[`../../internal/uilocale/${active}-desktop.json`];
  if (!loadDesktop) return load();
  const [catalog, desktopMessages] = await Promise.all([load(), loadDesktop()]);
  if (active === "ru") {
    const { default: networkMessages } = await import("./ru-network-messages.json");
    return { ...catalog, ...desktopMessages, ...networkMessages };
  }
  return { ...catalog, ...desktopMessages };
}

export async function applyInterfaceLanguage(preference, catalog) {
  const language = languages.find(item => item.id === preference.active);
  if (!language) throw new Error(translate("请选择支持的界面语言。"));
  setMessages(catalog ?? await prepareInterfaceLanguage(language.id));
  document.documentElement.lang = language.id;
  document.documentElement.dir = language.rtl ? "rtl" : "ltr";
  state = { language: preference.language, active: language.id };
  for (const listener of listeners) listener();
}

export function useTranslation() {
  useInterfaceLanguage();
  return translate;
}
