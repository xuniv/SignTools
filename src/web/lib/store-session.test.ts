import { afterEach, describe, expect, test } from "bun:test";
import { APIError } from "./api";
import { accountRequest, applyTaskSession, startAccountTask, type AccountTask } from "./store-session";
import { clientId, loadAccounts, removeAccount, saveAccount, type StorageLike, type VaultAccount } from "./vault";

class MemoryStorage implements StorageLike {
  private values = new Map<string, string>();
  get length() {
    return this.values.size;
  }
  key(index: number) {
    return [...this.values.keys()][index] ?? null;
  }
  getItem(key: string) {
    return this.values.get(key) ?? null;
  }
  setItem(key: string, value: string) {
    this.values.set(key, value);
  }
  removeItem(key: string) {
    this.values.delete(key);
  }
}
const originalFetch = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = originalFetch;
});
function mockFetch(work: (url: string, options?: RequestInit) => Promise<Response>) {
  globalThis.fetch = ((url: string | URL | Request, options?: RequestInit) =>
    work(String(url), options)) as typeof fetch;
}
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((yes) => {
    resolve = yes;
  });
  return { promise, resolve };
}
const account = (revision = 1, fields: Partial<VaultAccount> = {}): VaultAccount => ({
  id: "local-one",
  accountId: "server-one",
  email: "one@example.test",
  name: "One",
  country: "US",
  storefront: "143441",
  session: "sealed-" + revision,
  sessionId: "lineage",
  revision,
  ...fields,
});
const update = (value: VaultAccount) => ({ session: value.session, account: { ...value, id: value.accountId } });
async function fixture() {
  const storage = new MemoryStorage();
  const owner = clientId(storage);
  const source = account();
  await saveAccount(source, storage);
  return { storage, owner, source };
}

describe("authenticated browser requests", () => {
  test("persists a rotated seal before surfacing an operation error", async () => {
    const { storage, owner, source } = await fixture();
    mockFetch(async () =>
      Response.json({ message: "Purchase could not complete.", ...update(account(2)) }, { status: 400 }),
    );
    try {
      await accountRequest("/api/store/purchase", source, owner, {}, { storage });
      throw new Error("Expected the operation to fail");
    } catch (reason) {
      expect(reason).toBeInstanceOf(APIError);
      expect((reason as Error).message).toBe("Purchase could not complete.");
      expect((await loadAccounts(storage))[0]?.session).toBe("sealed-2");
    }
  });

  test("keeps an in-flight authenticated response when its dialog closes", async () => {
    const { storage, owner, source } = await fixture();
    const response = deferred<Response>();
    const sent = deferred<void>();
    let fetchSignal: AbortSignal | null | undefined;
    mockFetch(async (_url, options) => {
      fetchSignal = options?.signal;
      sent.resolve();
      return response.promise;
    });
    const controller = new AbortController();
    const result = accountRequest("/api/store/versions", source, owner, {}, { storage, signal: controller.signal });
    await sent.promise;
    controller.abort();
    response.resolve(Response.json(update(account(3))));
    await result;
    expect(fetchSignal).toBeUndefined();
    expect((await loadAccounts(storage))[0]?.revision).toBe(3);
  });

  test("queued operations use the newest saved seal and queued cancellation sends no request", async () => {
    const { storage, owner, source } = await fixture();
    const response = deferred<Response>();
    const sent = deferred<void>();
    const bodies: string[] = [];
    mockFetch(async (_url, options) => {
      bodies.push(JSON.parse(String(options?.body)).session);
      if (bodies.length === 1) {
        sent.resolve();
        return response.promise;
      }
      return Response.json(update(account(3)));
    });
    const first = accountRequest("/api/store/rotate", source, owner, {}, { storage });
    await sent.promise;
    const second = accountRequest("/api/store/purchase", source, owner, {}, { storage });
    response.resolve(Response.json(update(account(2))));
    await Promise.all([first, second]);
    expect(bodies).toEqual(["sealed-1", "sealed-2"]);

    const controller = new AbortController();
    controller.abort();
    await expect(
      accountRequest("/api/store/versions", source, owner, {}, { storage, signal: controller.signal }),
    ).rejects.toBeInstanceOf(Error);
    expect(bodies).toHaveLength(2);
  });

  test("an error envelope for another account never changes the request account", async () => {
    const { storage, owner, source } = await fixture();
    mockFetch(async () =>
      Response.json(
        { message: "Rejected", ...update(account(10, { email: "other@example.test", accountId: "other" })) },
        { status: 400 },
      ),
    );
    await expect(accountRequest("/api/store/rotate", source, owner, {}, { storage })).rejects.toThrow("Rejected");
    expect((await loadAccounts(storage))[0]?.revision).toBe(1);
  });

  test("error objects retain only public account metadata and never display an entire session envelope", async () => {
    const { storage, owner, source } = await fixture();
    mockFetch(async () =>
      Response.json(
        { ...update(account(2)), account: { ...update(account(2)).account, password: "synthetic-private-password" } },
        { status: 400 },
      ),
    );
    try {
      await accountRequest("/api/store/purchase", source, owner, {}, { storage });
      throw new Error("Expected the operation to fail");
    } catch (reason) {
      expect((reason as APIError).message).toBe("Request failed (400)");
      expect(JSON.stringify(reason)).not.toContain("synthetic-private-password");
      expect((await loadAccounts(storage))[0]?.revision).toBe(2);
    }
  });
});

describe("background account state", () => {
  test("failed and cancelled tasks retain rotated sessions without touching another account", async () => {
    const { storage, owner, source } = await fixture();
    const other = account(1, { id: "local-two", accountId: "server-two", email: "two@example.test", country: "KR" });
    await saveAccount(other, storage);
    storage.setItem(
      "signtools.tasks.accounts",
      JSON.stringify({
        failed: [{ id: source.id, accountId: source.accountId }],
        cancelled: [{ id: source.id, accountId: source.accountId }],
      }),
    );
    expect(await applyTaskSession({ id: "failed", state: "failed", result: update(account(2)) }, owner, storage)).toBe(
      true,
    );
    expect(
      await applyTaskSession({ id: "cancelled", state: "cancelled", result: update(account(3)) }, owner, storage),
    ).toBe(true);
    const saved = await loadAccounts(storage);
    expect(saved.find((item) => item.id === source.id)?.revision).toBe(3);
    expect(saved.find((item) => item.id === other.id)?.revision).toBe(1);
    await removeAccount(source.id, storage);
    expect(await applyTaskSession({ id: "failed", state: "failed", result: update(account(9)) }, owner, storage)).toBe(
      false,
    );
    expect(await loadAccounts(storage)).toHaveLength(1);
  });

  test("holds the download account until its terminal seal is saved", async () => {
    const { storage, owner, source } = await fixture();
    const terminalResponse = deferred<Response>();
    const task: AccountTask = { id: "download-task", state: "running" };
    const finished = { ...task, state: "failed", result: update(account(2)) };
    const sent: string[] = [];
    mockFetch(async (url, options) => {
      if (url === "/api/store/download") return Response.json(task);
      if (url.startsWith("/api/tasks/download-task?")) return terminalResponse.promise;
      if (url.startsWith("/api/tasks?")) return Response.json({ tasks: [finished] });
      sent.push(JSON.parse(String(options?.body)).session);
      return Response.json(update(account(3)));
    });
    await startAccountTask("/api/store/download", [source], owner, () => ({}), { storage });
    const next = accountRequest("/api/store/purchase", source, owner, {}, { storage });
    expect(sent).toHaveLength(0);
    terminalResponse.resolve(Response.json(finished));
    await next;
    expect(sent).toEqual(["sealed-2"]);
    expect((await loadAccounts(storage))[0]?.revision).toBe(3);
  });

  test("a new tab reconciles an unfinished download before sending another operation", async () => {
    const { storage, owner, source } = await fixture();
    storage.setItem(
      "signtools.tasks.accounts",
      JSON.stringify({ old: [{ id: source.id, accountId: source.accountId }] }),
    );
    const calls: string[] = [];
    mockFetch(async (url, options) => {
      calls.push(url);
      if (url.startsWith("/api/tasks?")) return Response.json({ tasks: [{ id: "old", state: "running" }] });
      if (url.startsWith("/api/tasks/old?"))
        return Response.json({ id: "old", state: "cancelled", result: update(account(4)) });
      expect(JSON.parse(String(options?.body)).session).toBe("sealed-4");
      return Response.json(update(account(5)));
    });
    await accountRequest("/api/store/rotate", source, owner, {}, { storage });
    expect(calls[0]).toContain("/api/tasks?");
    expect(calls[1]).toContain("/api/tasks/old?");
    expect(calls[2]).toBe("/api/store/rotate");
  });

  test("an active download does not block operations for another account", async () => {
    const { storage, owner, source } = await fixture();
    const other = account(1, { id: "local-two", accountId: "server-two", email: "two@example.test" });
    await saveAccount(other, storage);
    const response = deferred<Response>();
    const settled = deferred<void>();
    mockFetch(async (url, options) => {
      if (url === "/api/store/download") return Response.json({ id: "running-task", state: "running" });
      if (url.startsWith("/api/tasks/running-task?")) return response.promise;
      expect(JSON.parse(String(options?.body)).session).toBe(other.session);
      return Response.json(update({ ...other, revision: 2, session: "other-new-session" }));
    });
    await startAccountTask("/api/store/download", [source], owner, () => ({}), {
      storage,
      onSettled: async () => settled.resolve(),
    });
    await accountRequest("/api/store/rotate", other, owner, {}, { storage });
    expect((await loadAccounts(storage)).find((item) => item.id === other.id)?.session).toBe("other-new-session");
    response.resolve(Response.json({ id: "running-task", state: "cancelled", result: update(account(2)) }));
    await settled.promise;
  });

  test("decryption repair candidates do not block account operations before a repair is needed", async () => {
    const { storage, owner, source } = await fixture();
    storage.setItem(
      "signtools.tasks.accounts",
      JSON.stringify({ decrypt: [{ id: source.id, accountId: source.accountId, blocking: false }] }),
    );
    const calls: string[] = [];
    mockFetch(async (url) => {
      calls.push(url);
      return Response.json(update(account(2)));
    });
    await accountRequest("/api/store/rotate", source, owner, {}, { storage });
    expect(calls).toEqual(["/api/store/rotate"]);
  });
});
