// The native file chooser answers only the desktop the user is looking at.
// A pending chooser from any other instance (a hidden Claude Desktop, another
// plugin application, a desktop that is not on screen) stays pending until its
// own view is shown.

const desktopKey = (id) => (id ? String(id) : "default");

// nativeChooserDesktops returns the desktop IDs whose upload choosers the
// native bridge may answer now, or null when none may be answered.
export function nativeChooserDesktops({
  settingsOpen = false,
  storageRecovery = false,
  windowVisible = true,
  managementPage = "",
  desktopOpen = false,
  accountPaneIDs = [],
  pluginDesktopOpen = false,
  pluginKey = "",
  pluginInstance = null,
}) {
  if (settingsOpen || storageRecovery || !windowVisible) return null;
  if (pluginDesktopOpen) {
    // Only the running instance the visible application itself reported.
    if (!pluginKey || pluginInstance?.key !== pluginKey || !pluginInstance.id) return null;
    return [pluginInstance.id];
  }
  if (managementPage || !desktopOpen) return null;
  return accountPaneIDs.length ? [...accountPaneIDs] : ["default"];
}

export function nativeChooserMatches(request, desktops) {
  if (!desktops?.length || !request) return false;
  return desktops.includes(desktopKey(request.desktop));
}
