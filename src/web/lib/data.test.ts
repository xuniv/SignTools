import { describe, expect, test } from "bun:test";
import {
  compareVersions,
  groupApps,
  preferredId,
  prefillOutput,
  readAppSortOrder,
  sourceFromApp,
  writeAppSortOrder,
  type AppItem,
} from "./data";
const app = (partial: Partial<AppItem>) =>
  ({
    Id: "1",
    Name: "Example",
    BundleId: "com.signed.example",
    Version: "1.0",
    ModTime: "2026-11-17T00:00:00Z",
    ...partial,
  }) as AppItem;
describe("app library", () => {
  test("defaults to the latest completed signing across every original version and bundle variant", () => {
    const groups = groupApps([
      app({
        Id: "new-version",
        GroupId: "com.zulu",
        Name: "Zulu",
        OriginalVersion: "9.0",
        SignedBundleId: "com.zulu.one",
        SignedAt: "2026-11-10T00:00:00Z",
      }),
      app({
        Id: "recent-signing",
        GroupId: "com.zulu",
        Name: "Zulu",
        OriginalVersion: "1.0",
        SignedBundleId: "com.zulu.two",
        SignedAt: "2026-11-25T00:00:00Z",
      }),
      app({
        Id: "alpha",
        GroupId: "com.alpha",
        Name: "Alpha",
        SignedAt: "2026-11-20T00:00:00Z",
        ModTime: "2026-12-01T00:00:00Z",
      }),
      app({
        Id: "new-upload",
        GroupId: "com.new",
        Name: "A new upload",
        Status: 3,
        SignedAt: "",
        ModTime: "2026-12-02T00:00:00Z",
      }),
    ]);
    expect(groups.map((group) => group.id)).toEqual(["com.zulu", "com.alpha", "com.new"]);
    expect(groups[0]?.versions.map((version) => version.version)).toEqual(["9.0", "1.0"]);
    expect(groups[0]?.apps).toHaveLength(2);
    expect(groups[0]?.versions[1]?.variants[0]?.bundleId).toBe("com.zulu.two");
  });
  test("retains prior signing recency during a queued or failed re-sign", () => {
    const apps = [
      app({ Id: "ready", GroupId: "com.ready", Status: 1, SignedAt: "2026-11-21T00:00:00Z" }),
      app({
        Id: "queued",
        GroupId: "com.queued",
        Status: 3,
        SignedAt: "2026-11-20T00:00:00Z",
        ModTime: "2026-12-01T00:00:00Z",
      }),
      app({ Id: "failed", GroupId: "com.failed", Status: 2, SignedAt: "2026-11-22T00:00:00Z" }),
    ];
    expect(groupApps(apps).map((group) => group.id)).toEqual(["com.failed", "com.ready", "com.queued"]);
  });
  test("least recently signed still compares each group's latest completion and leaves unknown dates last", () => {
    const apps = [
      app({ Id: "a-old", GroupId: "com.a", SignedAt: "2026-11-01T00:00:00Z" }),
      app({ Id: "a-new", GroupId: "com.a", SignedAt: "2026-11-20T00:00:00Z" }),
      app({ Id: "b", GroupId: "com.b", SignedAt: "2026-11-10T00:00:00Z" }),
      app({ Id: "unknown", GroupId: "com.unknown", SignedAt: "", ModTime: "2026-10-01T00:00:00Z" }),
    ];
    expect(groupApps(apps, "signed-oldest").map((group) => group.id)).toEqual(["com.b", "com.a", "com.unknown"]);
  });
  test("uses ready build dates from older servers and handles missing or malformed signing dates", () => {
    const apps = [
      app({ Id: "queued", Name: "Queued", GroupId: "com.queued", Status: 3, ModTime: "2026-12-01T00:00:00Z" }),
      app({ Id: "legacy", Name: "Legacy", GroupId: "com.legacy", Status: 1 }),
      app({ Id: "failed", Name: "Failed", GroupId: "com.failed", Status: 2, ModTime: "2026-12-02T00:00:00Z" }),
      app({ Id: "invalid", Name: "Invalid", GroupId: "com.invalid", Status: 1, SignedAt: "invalid" }),
      app({ Id: "missing", Name: "Missing", GroupId: "com.missing", Status: 1, ModTime: "" }),
      app({ Id: "empty", Name: "Empty", GroupId: "com.empty", Status: 1, SignedAt: "" }),
    ];
    const groups = groupApps(apps);
    expect(groups.map((group) => group.id)).toEqual([
      "com.legacy",
      "com.empty",
      "com.failed",
      "com.invalid",
      "com.missing",
      "com.queued",
    ]);
    expect(groups[0]?.lastSignedAt).toBe(Date.parse("2026-11-17T00:00:00Z"));
    expect(groups.slice(1).every((group) => group.lastSignedAt === null)).toBe(true);
  });
  test("sorts names naturally and breaks equal names and dates by original identity", () => {
    const apps = [
      app({ Id: "ten", Name: "App 10", GroupId: "com.ten", SignedAt: "2026-11-20T00:00:00Z" }),
      app({ Id: "two-b", Name: "App 2", GroupId: "com.b", SignedAt: "2026-11-20T00:00:00Z" }),
      app({ Id: "two-a", Name: "App 2", GroupId: "com.a", SignedAt: "2026-11-20T00:00:00Z" }),
    ];
    expect(groupApps(apps, "name-asc").map((group) => group.id)).toEqual(["com.a", "com.b", "com.ten"]);
    expect(groupApps(apps, "name-desc").map((group) => group.id)).toEqual(["com.ten", "com.a", "com.b"]);
    expect(groupApps(apps).map((group) => group.id)).toEqual(["com.a", "com.b", "com.ten"]);
    expect(groupApps([...apps].reverse()).map((group) => group.id)).toEqual(["com.a", "com.b", "com.ten"]);
  });
  test("groups original identities across profiles and sorts numeric versions", () => {
    const groups = groupApps([
      app({ Id: "a", GroupId: "com.example", Version: "2.9", ProfileName: "One" }),
      app({ Id: "b", GroupId: "com.example", BundleId: "other.signed", Version: "2.10", ProfileName: "Two" }),
      app({ Id: "c", GroupId: "com.example", Version: "2.10" }),
    ]);
    expect(groups).toHaveLength(1);
    expect(groups[0]?.versions.map((v) => v.version)).toEqual(["2.10", "2.9"]);
    expect(groups[0]?.versions[0]?.builds).toHaveLength(2);
  });
  test("stable releases sort after prereleases", () => {
    expect(compareVersions("1.0", "1.0-beta")).toBeGreaterThan(0);
    expect(compareVersions("1.0-beta.10", "1.0-beta.2")).toBeGreaterThan(0);
    expect(compareVersions("1.0", "1.0.0")).toBe(0);
    expect(compareVersions("1.0+build1", "1.0+build2")).toBe(0);
    expect(compareVersions("1.0-1", "1.0-alpha")).toBeLessThan(0);
  });
  test("missing source identities stay separate by filename", () => {
    expect(
      groupApps([app({ BundleId: "", Name: "One.ipa" }), app({ Id: "2", BundleId: "", Name: "Two.ipa" })]),
    ).toHaveLength(2);
  });
  test("uses valid browser choice then server name/id then first item", () => {
    const items = [
      { Id: "a", Name: "Fast" },
      { Id: "b", Name: "Remote" },
    ];
    expect(preferredId(items, "b", "a")).toBe("b");
    expect(preferredId(items, "gone", "Remote")).toBe("b");
    expect(preferredId(items, null, "unknown")).toBe("a");
    expect(preferredId([], null, "")).toBe("");
  });
});

test("remembers a recognized library sorting preference and defaults invalid or older saved settings", () => {
  const original = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  const saved = new Map<string, string>();
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true,
    value: {
      getItem: (key: string) => saved.get(key) ?? null,
      setItem: (key: string, value: string) => saved.set(key, value),
    },
  });
  try {
    expect(readAppSortOrder()).toBe("signed-newest");
    writeAppSortOrder("name-desc");
    expect(readAppSortOrder()).toBe("name-desc");
    writeAppSortOrder("signed-oldest");
    expect(readAppSortOrder()).toBe("signed-oldest");
    for (const invalid of ['"removed-option"', "null", "{}", "["]) {
      saved.set("signtools.appSort", invalid);
      expect(readAppSortOrder()).toBe("signed-newest");
    }
    Object.defineProperty(globalThis, "localStorage", {
      configurable: true,
      get: () => {
        throw new Error("Browser storage is unavailable");
      },
    });
    expect(readAppSortOrder()).toBe("signed-newest");
    expect(() => writeAppSortOrder("name-asc")).not.toThrow();
  } finally {
    if (original) Object.defineProperty(globalThis, "localStorage", original);
    else Reflect.deleteProperty(globalThis, "localStorage");
  }
});
test("keeps original version identity and separates signed bundle variants", () => {
  const groups = groupApps([
    app({
      Id: "one",
      GroupId: "com.original",
      OriginalVersion: "1.0",
      Version: "1.0",
      SignedBundleId: "com.variant.one",
      SignedDisplayName: "One",
    }),
    app({
      Id: "two",
      GroupId: "com.original",
      OriginalVersion: "1.0",
      Version: "9.0",
      SignedBundleId: "com.variant.two",
      SignedDisplayName: "Two",
    }),
    app({
      Id: "three",
      GroupId: "com.original",
      OriginalVersion: "1.0",
      SignedBundleId: "com.variant.one",
      ProfileName: "Other profile",
    }),
  ]);
  expect(groups).toHaveLength(1);
  expect(groups[0]?.versions).toHaveLength(1);
  expect(groups[0]?.versions[0]?.variants).toHaveLength(2);
  expect(
    groups[0]?.versions[0]?.variants.find((variant) => variant.bundleId === "com.variant.one")?.builds,
  ).toHaveLength(2);
});

test("async IPA prefill preserves manually edited output ID and name", () => {
  const original = { bundleId: "com.original", displayName: "Original", version: "1.2", buildVersion: "3" };
  expect(
    prefillOutput(
      { bundleId: "com.custom", displayName: "Custom", bundleIdEdited: true, displayNameEdited: true },
      original,
    ),
  ).toEqual({ bundleId: "com.custom", displayName: "Custom", bundleIdEdited: true, displayNameEdited: true });
  expect(
    prefillOutput({ bundleId: "", displayName: "", bundleIdEdited: false, displayNameEdited: false }, original)
      .displayName,
  ).toBe("Original");
  expect(
    sourceFromApp(
      app({
        GroupId: "com.original",
        OriginalDisplayName: "Original",
        SignedDisplayName: "Edited",
        OriginalVersion: "1.2",
        Version: "9.0",
        OriginalBuildVersion: "3",
      }),
    ).metadata,
  ).toMatchObject(original);
});
