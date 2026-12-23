import type { ModuleDescriptor } from "../core/module-host";
import { MODULES } from "../modules";

// Use the shipped descriptor in the full client. Core-only has no feature modules,
// so simulate just the flag and default-off contract for tests of the host UI.
function reviewDescriptor(): ModuleDescriptor {
  if (MODULES.length) {
    const descriptor = MODULES.find((m) => m.id === "external-review");
    if (!descriptor) throw new Error("Missing external-review module");
    return descriptor;
  }
  return {
    id: "external-review", feature: "module.external-review", defaultOff: true,
    title: () => "External reviews", description: () => "External reviews", load: async () => ({}),
  };
}

export const externalReview = reviewDescriptor();
