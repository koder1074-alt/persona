package integrationcatalog

import (
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

func primaryBlocker(item assistantwire.CapabilityCatalogItem, node *integrationNode, rejected bool) assistantwire.CapabilityReasonCode {
	if lifecycle := item.ModuleLifecycle; lifecycle != nil && !lifecycle.Loaded {
		switch {
		case !lifecycle.Enabled && item.Availability.State == assistantwire.CapabilityStateModuleOff:
			return assistantwire.CapabilityReasonCodeDisabled
		case lifecycle.RestartRequired && lifecycle.Enabled:
			return assistantwire.CapabilityReasonCodeRestartRequired
		case rejected && !node.officialProvider:
			return assistantwire.CapabilityReasonCodeModuleLoadFailed
		case missingExtensionProvider(item, node):
			// There is no installed provider to inspect, including a cold disable transition whose saved
			// preference and applied runtime state disagree. A genuine module_off item was handled above.
			return assistantwire.CapabilityReasonCodeMissingDependency
		case !lifecycle.Enabled:
			return assistantwire.CapabilityReasonCodeDisabled
		case lifecycle.RestartRequired:
			return assistantwire.CapabilityReasonCodeRestartRequired
		case !node.officialProvider:
			return assistantwire.CapabilityReasonCodeModuleLoadFailed
		}
		if blocker := availabilityBlocker(node); blocker != "" {
			return blocker
		}
		return assistantwire.CapabilityReasonCodeDisabled
	}
	providerMissing := missingExtensionProvider(item, node)
	if providerMissing {
		// Metadata-only hosts (for example Health) can report their built-in module as loaded even though the
		// standalone extension that owns the product is absent.
		return assistantwire.CapabilityReasonCodeMissingDependency
	}
	if item.RelationshipIssue == assistantwire.CapabilityRelationshipIssueOwnerUnavailable {
		return assistantwire.CapabilityReasonCodeReadFailed
	}
	if item.RelationshipIssue != "" {
		return assistantwire.CapabilityReasonCodeOwnerUnverified
	}
	if blocker := availabilityBlocker(node); blocker != "" || node.key.kind != assistantwire.IntegrationKindExtension {
		return blocker
	}
	if len(item.Contributions) != 1 || item.Contributions[0].Count != 1 {
		return ""
	}
	point := item.Contributions[0]
	var kind assistantwire.IntegrationKind
	switch point.Point {
	case "connector", "connectors":
		kind = assistantwire.IntegrationKindConnector
	case "channel", "channels":
		kind = assistantwire.IntegrationKindChannel
	default:
		return ""
	}
	connection := Resource(kind, assistantwire.IntegrationResourceID(point.Names[0]))
	for _, child := range node.children {
		if child.key == connection {
			return availabilityBlocker(child)
		}
	}
	return ""
}

func missingExtensionProvider(item assistantwire.CapabilityCatalogItem, node *integrationNode) bool {
	lifecycle := item.ModuleLifecycle
	// A saved-off placeholder is a real user preference, not a missing provider. An enabled module that is still
	// unloaded while pending restart has no installed standalone provider yet and must still be classified here.
	savedOff := lifecycle != nil && !lifecycle.Enabled &&
		item.Availability.State == assistantwire.CapabilityStateModuleOff
	return lifecycle != nil && !savedOff &&
		node.catalogOnly && node.key.kind == assistantwire.IntegrationKindExtension &&
		node.item.Origin == assistantwire.IntegrationOriginBuiltinExtension
}

func availabilityBlocker(node *integrationNode) assistantwire.CapabilityReasonCode {
	availability := node.item.Availability
	switch {
	case availability.State == assistantwire.IntegrationStateModuleOff || availability.State == assistantwire.IntegrationStateDisabled:
		return assistantwire.CapabilityReasonCodeDisabled
	case node.blocker != "":
		return node.blocker
	case availability.State == assistantwire.IntegrationStateAvailable || availability.State == assistantwire.IntegrationStateReadOnly:
		return ""
	case availability.Reason == assistantwire.IntegrationReasonManagedElsewhere:
		return assistantwire.CapabilityReasonCodeOwnerUnverified
	case availability.Reason != "":
		return assistantwire.CapabilityReasonCode(availability.Reason)
	case availability.State == assistantwire.IntegrationStateNeedsSetup:
		return assistantwire.CapabilityReasonCodeNotConfigured
	default:
		return assistantwire.CapabilityReasonCodeReadFailed
	}
}

func effectiveState(lang i18n.Lang, code assistantwire.CapabilityReasonCode, providerMissing bool) *assistantwire.CapabilityEffectiveState {
	providerMissingValue := providerMissing
	if code == "" {
		return &assistantwire.CapabilityEffectiveState{
			Usable: true, State: assistantwire.CapabilityEffectiveStatusReady,
			NextAction: assistantwire.CapabilityNextActionNone, ProviderMissing: &providerMissingValue,
		}
	}
	result := &assistantwire.CapabilityEffectiveState{
		State: assistantwire.CapabilityEffectiveStatusUnavailable, ReasonCode: code,
		NextAction: assistantwire.CapabilityNextActionInspectError, ProviderMissing: &providerMissingValue,
	}
	switch code {
	case assistantwire.CapabilityReasonCodeDisabled:
		result.State, result.NextAction = assistantwire.CapabilityEffectiveStatusDisabled, assistantwire.CapabilityNextActionEnable
	case assistantwire.CapabilityReasonCodeRestartRequired:
		result.State, result.NextAction = assistantwire.CapabilityEffectiveStatusRestartRequired, assistantwire.CapabilityNextActionRestart
	case assistantwire.CapabilityReasonCodeNoPermission:
		result.State, result.NextAction = assistantwire.CapabilityEffectiveStatusPermissionRequired, assistantwire.CapabilityNextActionGrantPermission
	case assistantwire.CapabilityReasonCodeNotConfigured, assistantwire.CapabilityReasonCodeSignedOut:
		result.State, result.NextAction = assistantwire.CapabilityEffectiveStatusSetupRequired, assistantwire.CapabilityNextActionConfigure
	case assistantwire.CapabilityReasonCodeDeviceOffline:
		result.State, result.NextAction = assistantwire.CapabilityEffectiveStatusDeviceOffline, assistantwire.CapabilityNextActionConnectDevice
	case assistantwire.CapabilityReasonCodeMissingDependency:
		result.NextAction = assistantwire.CapabilityNextActionInstall
	case assistantwire.CapabilityReasonCodeRateLimited:
		result.NextAction = assistantwire.CapabilityNextActionRetryLater
	case assistantwire.CapabilityReasonCodeModuleLoadFailed, assistantwire.CapabilityReasonCodeNotConnected,
		assistantwire.CapabilityReasonCodeRuntimeError, assistantwire.CapabilityReasonCodeReadFailed,
		assistantwire.CapabilityReasonCodeOwnerUnverified, assistantwire.CapabilityReasonCodeIncompatible:
	default:
		result.ReasonCode = assistantwire.CapabilityReasonCodeReadFailed
	}
	result.Reason = assistantwire.CapabilityReasonText(i18n.T(lang, "extension-catalog."+string(result.ReasonCode)))
	return result
}
