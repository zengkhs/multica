import { describe, expect, it } from "vitest";
import { CODEFREEO_PROVIDER, pickDefaultRuntime } from "./preferred";

const runtime = (id: string, provider: string) => ({ id, provider });

describe("pickDefaultRuntime", () => {
  it("keeps the plain list order without an active srdcloud binding", () => {
    const list = [
      runtime("rt-claude", "claude"),
      runtime("rt-codefree", CODEFREEO_PROVIDER),
    ];
    expect(pickDefaultRuntime(list, false)).toBe(list[0]);
  });

  it("prefers the codefree-o runtime when the binding is active", () => {
    const codefree = runtime("rt-codefree", CODEFREEO_PROVIDER);
    const list = [runtime("rt-claude", "claude"), codefree];
    expect(pickDefaultRuntime(list, true)).toBe(codefree);
  });

  it("falls back to list order when no codefree-o runtime is usable", () => {
    const list = [runtime("rt-claude", "claude"), runtime("rt-codex", "codex")];
    expect(pickDefaultRuntime(list, true)).toBe(list[0]);
  });

  it("picks the first codefree-o when several are online", () => {
    const first = runtime("rt-codefree-1", CODEFREEO_PROVIDER);
    const list = [first, runtime("rt-codefree-2", CODEFREEO_PROVIDER)];
    expect(pickDefaultRuntime(list, true)).toBe(first);
  });

  it("returns undefined for an empty list under either preference", () => {
    expect(pickDefaultRuntime([], true)).toBeUndefined();
    expect(pickDefaultRuntime([], false)).toBeUndefined();
  });
});