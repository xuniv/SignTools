import type { AccountSessionUpdate } from "./vault";

export class APIError extends Error implements AccountSessionUpdate {
  readonly session?: string;
  readonly account?: AccountSessionUpdate["account"];

  constructor(
    message: string,
    readonly status: number,
    update: AccountSessionUpdate = {},
  ) {
    super(message);
    this.name = "APIError";
    this.session = typeof update.session === "string" ? update.session : undefined;
    if (update.account && typeof update.account === "object") {
      const account: NonNullable<AccountSessionUpdate["account"]> = {};
      for (const key of ["id", "email", "name", "country", "storefront", "sessionId"] as const) {
        const value = update.account[key];
        if (typeof value === "string") account[key] = value;
      }
      if (Number.isSafeInteger(update.account.revision)) account.revision = update.account.revision;
      this.account = account;
    }
  }
}

export async function request<T = unknown>(url: string, options: RequestInit = {}): Promise<T> {
  const response = await fetch(url, {
    credentials: "same-origin",
    redirect: "manual",
    ...options,
    headers: { "X-Requested-With": "fetch", ...options.headers },
  });
  if (response.type === "opaqueredirect" || response.status === 401)
    throw new APIError("Your session expired. Open the login page and try again.", response.status);
  if (!response.ok) {
    let message = await response.text();
    let update: AccountSessionUpdate = {};
    try {
      const body = JSON.parse(message);
      message = typeof body.message === "string" ? body.message : `Request failed (${response.status})`;
      update = body;
    } catch {}
    throw new APIError(message || `Request failed (${response.status})`, response.status, update);
  }
  if (response.status === 204) return undefined as T;
  return response.headers.get("content-type")?.includes("application/json")
    ? (response.json() as Promise<T>)
    : ((await response.text()) as T);
}
export function postJSON<T = unknown>(url: string, data: unknown) {
  return request<T>(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
}
