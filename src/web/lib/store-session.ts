import { APIError, request } from "./api";
import {
  clientId,
  loadAccounts,
  sameAccount,
  updateAccountSession,
  withVaultLock,
  type AccountSessionUpdate,
  type StorageLike,
  type VaultAccount,
} from "./vault";

export type AccountTask = {
  id: string;
  state: string;
  result?: AccountSessionUpdate;
};
type TaskAccount = Pick<VaultAccount, "id" | "accountId" | "sessionId" | "revision"> & { blocking?: boolean };
const TASK_ACCOUNTS = "signtools.tasks.accounts";
const terminal = (state: string) => state === "succeeded" || state === "failed" || state === "cancelled";
const storageFor = (storage?: StorageLike) => storage || localStorage;

function taskAccounts(storage: StorageLike): Record<string, TaskAccount[]> {
  const result: Record<string, TaskAccount[]> = {};
  try {
    const saved = JSON.parse(storage.getItem(TASK_ACCOUNTS) || "{}");
    for (const [id, value] of Object.entries(saved)) {
      if (typeof value === "string") result[id] = [{ id: value }];
      else if (Array.isArray(value))
        result[id] = value.filter((item): item is TaskAccount => item && typeof item.id === "string");
    }
  } catch {}
  return result;
}

export async function applyTaskSession(
  task: AccountTask,
  owner: string,
  storage: StorageLike = storageFor(),
): Promise<boolean> {
  if (!task.result?.session || !terminal(task.state) || clientId(storage) !== owner) return false;
  const account = task.result.account;
  const expected = taskAccounts(storage)[task.id];
  const candidates = (await loadAccounts(storage)).filter((item) => {
    if (
      expected?.length &&
      !expected.some((source) => source.id === item.id && (!source.accountId || source.accountId === item.accountId))
    )
      return false;
    if (account?.email && item.email.toLowerCase() !== account.email.toLowerCase()) return false;
    if (item.accountId && account?.id && item.accountId !== account.id) return false;
    if (item.accountId && account?.id === item.accountId && expected?.length) return true;
    if (item.sessionId && account?.sessionId === item.sessionId) return true;
    // Legacy records without a known server identity need their submitted
    // predecessor to remain unchanged before adopting another lineage.
    if (expected?.length)
      return expected.some(
        (source) => source.id === item.id && source.sessionId === item.sessionId && source.revision === item.revision,
      );
    return !item.sessionId && item.country === account?.country;
  });
  const current = candidates.find((item) => item.sessionId && item.sessionId === account?.sessionId) || candidates[0];
  return current ? updateAccountSession(current, task.result, owner, storage) : false;
}

async function waitForTask<T extends AccountTask>(task: T, owner: string, storage: StorageLike, signal?: AbortSignal) {
  let current: AccountTask = task;
  while (!terminal(current.state)) {
    signal?.throwIfAborted();
    current = await request<AccountTask>(
      `/api/tasks/${encodeURIComponent(current.id)}?clientId=${encodeURIComponent(owner)}`,
      { signal },
    );
    if (!terminal(current.state)) await new Promise((resolve) => setTimeout(resolve, 1000));
  }
  await applyTaskSession(current, owner, storage);
}

async function withCurrentAccounts<T>(
  sources: VaultAccount[],
  owner: string,
  work: (current: VaultAccount[]) => Promise<T>,
  storage: StorageLike,
  signal?: AbortSignal,
): Promise<T> {
  const unique = [...new Map(sources.map((source) => [source.id, source])).values()].sort((a, b) =>
    a.id.localeCompare(b.id),
  );
  const run = async () => {
    signal?.throwIfAborted();
    if (clientId(storage) !== owner) throw new Error("The browser vault changed. Try again.");
    const pending = taskAccounts(storage);
    const ids = Object.keys(pending).filter((id) =>
      pending[id]!.some(
        (reference) =>
          reference.blocking !== false &&
          unique.some(
            (source) =>
              source.id === reference.id &&
              (!reference.accountId || !source.accountId || reference.accountId === source.accountId),
          ),
      ),
    );
    // A tab can close while a background operation is running. Its persisted
    // task references let the next tab recover the seal before sending more work.
    if (ids.length) {
      const { tasks } = await request<{ tasks: AccountTask[] }>("/api/tasks?clientId=" + encodeURIComponent(owner), {
        signal,
      });
      for (const task of tasks || []) if (ids.includes(task.id)) await waitForTask(task, owner, storage, signal);
    }
    const saved = await loadAccounts(storage);
    const current = unique.map((source) => saved.find((account) => account.id === source.id));
    if (current.some((account, index) => !account || !sameAccount(unique[index]!, account)))
      throw new Error("This Apple account changed or was removed. Select the account and try again.");
    if (clientId(storage) !== owner) throw new Error("The browser vault changed. Try again.");
    return work(current as VaultAccount[]);
  };
  const acquire = (index: number): Promise<T> =>
    index === unique.length
      ? run()
      : withVaultLock(`store:${owner}:${unique[index]!.id}`, () => acquire(index + 1), storage, signal);
  return acquire(0);
}

async function sendAccountRequest<T extends AccountSessionUpdate>(
  url: string,
  current: VaultAccount,
  owner: string,
  fields: Record<string, unknown>,
  storage: StorageLike,
  signal?: AbortSignal,
): Promise<T> {
  signal?.throwIfAborted();
  try {
    // Once an authenticated operation starts, finish receiving its sealed
    // state even when its dialog closes. Only queued work is abortable: Apple
    // may rotate a token before it notices a disconnected browser request.
    const result = await request<T>(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ...fields, clientId: owner, session: current.session }),
    });
    await updateAccountSession(current, result, owner, storage);
    return result;
  } catch (reason) {
    if (reason instanceof APIError) await updateAccountSession(current, reason, owner, storage);
    throw reason;
  }
}

export async function accountRequest<T extends AccountSessionUpdate>(
  url: string,
  source: VaultAccount,
  owner: string,
  fields: Record<string, unknown> = {},
  options: { signal?: AbortSignal; storage?: StorageLike } = {},
): Promise<T> {
  const { signal } = options;
  const storage = storageFor(options.storage);
  return withCurrentAccounts(
    [source],
    owner,
    ([current]) => sendAccountRequest<T>(url, current!, owner, fields, storage, signal),
    storage,
    signal,
  );
}

export function startAccountTask<T extends AccountTask>(
  url: string,
  sources: VaultAccount[],
  owner: string,
  fields: (current: VaultAccount[]) => Record<string, unknown>,
  options: {
    storage?: StorageLike;
    references?: VaultAccount[];
    onSettled?: () => Promise<void>;
    onError?: (reason: unknown) => void;
  } = {},
): Promise<T> {
  const storage = storageFor(options.storage);
  let started = false;
  let resolve!: (task: T) => void;
  let reject!: (reason: unknown) => void;
  const initial = new Promise<T>((yes, no) => {
    resolve = yes;
    reject = no;
  });
  // Keep all candidate account locks until Apple work ends and the returned
  // session is saved, including on failure and cancellation.
  void withCurrentAccounts(
    sources,
    owner,
    async (current) => {
      const task =
        current.length === 1
          ? await sendAccountRequest<T & AccountSessionUpdate>(url, current[0]!, owner, fields(current), storage)
          : await request<T>(url, {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              body: JSON.stringify({ ...fields(current), clientId: owner }),
            });
      await withVaultLock(
        "vault",
        async () => {
          if (clientId(storage) !== owner) throw new Error("The browser vault changed. Try again.");
          const mapping = taskAccounts(storage);
          mapping[task.id] = (options.references || current).map(({ id, accountId, sessionId, revision }) => ({
            id,
            accountId,
            sessionId,
            revision,
            blocking: sources.length > 0,
          }));
          storage.setItem(TASK_ACCOUNTS, JSON.stringify(Object.fromEntries(Object.entries(mapping).slice(-256))));
        },
        storage,
      );
      started = true;
      resolve(task);
      await waitForTask(task, owner, storage);
      await options.onSettled?.();
    },
    storage,
  ).catch((reason) => {
    if (!started) reject(reason);
    else options.onError?.(reason);
  });
  return initial;
}
