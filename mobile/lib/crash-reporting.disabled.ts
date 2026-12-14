import type * as Reporting from "./crash-reporting";

// Use the enabled implementation's signatures without loading its SDK.
export const crashReportingEnabled = false;
export const reportError: typeof Reporting.reportError = () => {};
export const recordCrashBreadcrumb: typeof Reporting.recordCrashBreadcrumb = () => {};
export const setCrashRoute: typeof Reporting.setCrashRoute = () => {};
