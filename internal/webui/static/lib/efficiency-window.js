// Insights uses the same window when starting an early read and rendering its controls.
export const WINDOWS = [7, 14, 28, 90];
export const DEFAULT_DAYS = 28;

export function historyDays({ history_since, as_of } = {}) {
  const span = Math.ceil((Date.parse(as_of) - Date.parse(history_since)) / 86400000);
  return Number.isFinite(span) ? span : null;
}

export function allowedWindows(days) {
  return days == null ? WINDOWS : WINDOWS.filter((d) => d <= Math.max(days, WINDOWS[0]));
}

export function efficiencyRange(days, to) {
  const end = new Date(Math.floor(to.getTime() / 60000) * 60000);
  return { from: new Date(end.getTime() - days * 86400000).toISOString(), to: end.toISOString() };
}
