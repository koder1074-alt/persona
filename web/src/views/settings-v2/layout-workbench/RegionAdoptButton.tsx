// A region's recommendation updates, in its fixed header: the list under it stays where it is (#42754).
import { t } from "../../../i18n";
import { Icon } from "../../../ui/icons";
import type { WorkbenchController } from "./useWorkbenchController";

export function RegionAdoptButton({ regionId, controller }: { regionId: string; controller: WorkbenchController }) {
  const { layout, status, adoption, overallAdoption } = controller;
  const summary = adoption.useServerPlan
    ? (() => {
        const region = adoption.serverRegionsById.get(regionId);
        return region
          ? {
              totalCount: region.totalChanges,
              safeCount: region.safeCount,
              customCount: region.overrideCount + region.dormantCount,
            }
          : undefined;
      })()
    : (() => {
        const plan = adoption.plansByRegion.get(regionId);
        return plan
          ? {
              totalCount: plan.changes.length,
              safeCount: plan.safeCount,
              customCount: plan.overrideCount,
            }
          : undefined;
      })();
  if (!summary || summary.safeCount === 0 || !layout.publicWritable || overallAdoption.dismissed) return null;
  const label = [
    t("settings-ui-layout.adopt_banner_title", { count: summary.totalCount }),
    t("settings-ui-layout.adopt_banner_safe", { count: summary.safeCount }),
    ...(summary.customCount > 0 ? [t("settings-ui-layout.adopt_banner_custom_kept", { count: summary.customCount })] : []),
  ].join(" · ");
  return (
    <button
      type="button"
      className="uil-region-adopt-btn"
      data-testid="uil-region-adopt-trigger"
      data-adopt-trigger={regionId}
      aria-haspopup="dialog"
      aria-label={label}
      title={label}
      disabled={!status.canWritePlacements}
      onClick={() => adoption.expand(regionId)}
    >
      <Icon name="spark" size={12} stroke={1.9} />
      <span>{summary.totalCount}</span>
    </button>
  );
}
