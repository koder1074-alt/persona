package persona.feature.settings

import android.app.Application
import androidx.compose.ui.semantics.SemanticsProperties
import androidx.compose.ui.state.ToggleableState
import androidx.compose.ui.test.SemanticsMatcher
import androidx.compose.ui.test.assert
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onNodeWithContentDescription
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.test.core.app.ApplicationProvider
import androidx.test.ext.junit.runners.AndroidJUnit4
import kotlinx.coroutines.flow.MutableStateFlow
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Before
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import persona.core.contracts.UIPlacementAccess
import persona.core.contracts.UIPlacementEdit
import persona.core.contracts.UIPlacementEditResult
import persona.core.contracts.UIPlacementEditor
import persona.core.contracts.UIPlacementEditorState
import persona.core.contracts.UIPlacementSnapshot
import persona.core.contracts.generated.UIPlacementApplyPlan
import persona.core.contracts.generated.UIPlacementEntryVariantID
import persona.core.contracts.generated.UIPlacementID
import persona.core.contracts.generated.UIPlacementIndent
import persona.core.contracts.generated.UIPlacementIndentAnchor
import persona.core.contracts.generated.UIPlacementLayout
import persona.core.contracts.generated.UIPlacementLeaf
import persona.core.contracts.generated.UIPlacementManagerID
import persona.core.contracts.generated.UIPlacementOwnerKind
import persona.core.contracts.generated.UIPlacementOwnerRef
import persona.core.contracts.generated.UIPlacementPatch
import persona.core.contracts.generated.UIPlacementPlan
import persona.core.contracts.generated.UIPlacementPlanChange
import persona.core.contracts.generated.UIPlacementPlanChangeState
import persona.core.contracts.generated.UIPlacementPlanSource
import persona.core.contracts.generated.UIPlacementPlanSourceKind
import persona.core.contracts.generated.UIPlacementPlanValue
import persona.core.contracts.generated.UIPlacementRecommendation
import persona.core.contracts.generated.UIPlacementRegionID
import persona.core.contracts.generated.UIPlacementRevision
import persona.core.contracts.generated.UIPlacementScope
import persona.core.contracts.generated.UIPlacementSlotID
import persona.core.contracts.generated.UIPlacementTimelineClassID
import persona.core.contracts.generated.UIPlacementTimelinePlanChange
import persona.core.contracts.generated.UIPlacementTimelinePosition
import persona.core.contracts.generated.UIPlacementVisibility
import persona.core.designsystem.PersonaTheme

@RunWith(AndroidJUnit4::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
@Config(sdk = [35], qualifiers = "en-w360dp-h960dp-xhdpi")
class OverallRecommendationSettingsTest {
    @get:Rule val rule = createComposeRule()

    private val owner = UIPlacementOwnerRef(
        UIPlacementOwnerKind.HubPublic, "hub", UIPlacementManagerID("layout-owner"),
    )
    private val global = UIPlacementScope("global")
    private val client = UIPlacementScope("android:compact")
    private val region = UIPlacementRegionID("core/conversation.header")
    private val overridden = UIPlacementID("core/conversation.files")
    private val safe = UIPlacementID("core/conversation.new-chat")

    private fun snapshot(
        digest: String = "digest-1",
        revision: String = "rev-1",
        planSupported: Boolean = true,
    ): UIPlacementSnapshot = UIPlacementSnapshot(
        layout = UIPlacementLayout(owner = owner, revision = UIPlacementRevision(revision)),
        recommendation = UIPlacementRecommendation(digest = digest),
        planSupported = planSupported,
    )

    private fun defaultPlan(revision: String = "rev-1", digest: String = "plan-1"): UIPlacementPlan = UIPlacementPlan(
        owner = owner,
        revision = UIPlacementRevision(revision),
        scope = client,
        source = UIPlacementPlanSource(UIPlacementPlanSourceKind.Recommendation),
        planDigest = digest,
        changes = listOf(
            UIPlacementPlanChange(
                key = "opaque-safe-key",
                regionId = region,
                id = safe,
                leaf = UIPlacementLeaf.Visibility,
                writeScope = client,
                current = UIPlacementPlanValue(visibility = UIPlacementVisibility.Pinned),
                target = UIPlacementPlanValue(visibility = UIPlacementVisibility.More),
                state = UIPlacementPlanChangeState.Update,
            ),
            UIPlacementPlanChange(
                key = "opaque-override-key",
                regionId = region,
                id = overridden,
                leaf = UIPlacementLeaf.Visibility,
                writeScope = client,
                current = UIPlacementPlanValue(visibility = UIPlacementVisibility.Pinned),
                target = UIPlacementPlanValue(visibility = UIPlacementVisibility.Hidden),
                state = UIPlacementPlanChangeState.Overrides,
            ),
        ),
        timelineChanges = listOf(
            UIPlacementTimelinePlanChange(
                key = "opaque-timeline-dormant",
                classId = UIPlacementTimelineClassID.ModeChange,
                writeScope = global,
                current = UIPlacementTimelinePosition.Outside,
                target = UIPlacementTimelinePosition.Inside,
                state = UIPlacementPlanChangeState.Dormant,
            ),
        ),
    )

    private class FakeEditor(
        snapshot: UIPlacementSnapshot,
        private val planProvider: (UIPlacementScope, UIPlacementPlanSource) -> UIPlacementPlan?,
        access: UIPlacementAccess = UIPlacementAccess.Ready,
        var nextEditResult: UIPlacementEditResult = UIPlacementEditResult.Saved,
    ) : UIPlacementEditor {
        override val state = MutableStateFlow(UIPlacementEditorState(snapshot, access))
        val patches = mutableListOf<UIPlacementPatch>()
        val planRequests = mutableListOf<Pair<UIPlacementScope, UIPlacementPlanSource>>()

        override fun refresh() = Unit

        override suspend fun edit(preview: UIPlacementSnapshot, change: UIPlacementEdit): UIPlacementEditResult {
            patches += change.patch(preview)
            return nextEditResult
        }

        override suspend fun fetchPlan(scope: UIPlacementScope, source: UIPlacementPlanSource): UIPlacementPlan? {
            planRequests += scope to source
            return planProvider(scope, source)
        }

        fun emit(snapshot: UIPlacementSnapshot) {
            state.value = UIPlacementEditorState(snapshot, UIPlacementAccess.Ready)
        }
    }

    @Before fun clearDismissals() {
        ApplicationProvider.getApplicationContext<Application>()
            .getSharedPreferences("layout-recommendation-updates", 0)
            .edit().clear().commit()
    }

    private fun render(editor: UIPlacementEditor) {
        rule.setContent {
            PersonaTheme(reduceMotion = true) {
                InterfaceLayoutSettingsPage(editor, "Assistant", null, emptyList(), {}, {})
            }
        }
    }

    private fun assertCheckbox(tag: String, state: ToggleableState) {
        rule.onNodeWithTag(tag, useUnmergedTree = true).assert(
            SemanticsMatcher.expectValue(SemanticsProperties.ToggleableState, state),
        )
    }

    @Test fun oldHubWithoutPlanCapabilityHidesRowAndKeepsSingleItemSettings() {
        val legacy = FakeEditor(
            snapshot = snapshot(planSupported = false),
            planProvider = { _, _ -> defaultPlan() },
        )
        render(legacy)
        rule.onNodeWithText("Recommended layout updates").assertDoesNotExist()
        // Single-item editing sections stay visible on old Hubs.
        rule.onNodeWithText("Composer tools").assertExists()
        assertEquals(0, legacy.planRequests.size)
    }

    @Test fun readOnlyHubHidesTheRowAndNeverWrites() {
        val readOnly = FakeEditor(
            snapshot = snapshot(),
            planProvider = { _, _ -> defaultPlan() },
            access = UIPlacementAccess.ReadOnly,
        )
        render(readOnly)
        rule.onNodeWithText("Recommended layout updates").assertDoesNotExist()
        assertEquals(0, readOnly.patches.size)
    }

    @Test fun previewPreselectsNewAndUpdateAndSubmitsBatchExclusiveApplyPlan() {
        val plan = defaultPlan()
        val editor = FakeEditor(
            snapshot = snapshot(),
            planProvider = { _, source ->
                if (source.kind == UIPlacementPlanSourceKind.Recommendation) plan else null
            },
        )
        render(editor)
        rule.waitForIdle()

        rule.onNodeWithText("Recommended layout updates").performClick()
        rule.onNodeWithText("Review layout updates").assertExists()
        rule.onNodeWithText("Replaces your custom setting", substring = true).assertExists()
        rule.onNodeWithText("Activates a saved choice that was not active yet", substring = true).assertExists()
        assertCheckbox("overall-change-opaque-safe-key", ToggleableState.On)
        assertCheckbox("overall-change-opaque-override-key", ToggleableState.Off)
        assertCheckbox("overall-change-opaque-timeline-dormant", ToggleableState.Off)

        rule.onNodeWithText("Apply selected").performClick()
        rule.waitForIdle()

        val patch = editor.patches.single()
        assertNull(patch.presetId)
        val applyOp = patch.operations.single() as UIPlacementApplyPlan
        assertEquals("plan-1", applyOp.planDigest)
        assertEquals(listOf("opaque-safe-key"), applyOp.selected)
    }

    @Test fun optingIntoOverrideAndTimelineChangesForwardsAllOpaqueKeys() {
        val plan = defaultPlan()
        val editor = FakeEditor(
            snapshot = snapshot(),
            planProvider = { _, source ->
                if (source.kind == UIPlacementPlanSourceKind.Recommendation) plan else null
            },
        )
        render(editor)
        rule.waitForIdle()

        rule.onNodeWithText("Recommended layout updates").performClick()
        rule.onNodeWithTag("overall-change-row-opaque-override-key").performClick()
        rule.onNodeWithTag("overall-change-row-opaque-timeline-dormant").performClick()
        rule.onNodeWithText("Apply selected").performClick()
        rule.waitForIdle()

        val patch = editor.patches.single()
        val applyOp = patch.operations.single() as UIPlacementApplyPlan
        assertEquals(
            listOf("opaque-safe-key", "opaque-override-key", "opaque-timeline-dormant"),
            applyOp.selected,
        )
    }

    @Test fun previewShowsNativeActionNamesLocalizedPresentationValuesAndTimelineChanges() {
        val messageRegion = UIPlacementRegionID("core/message.footer")
        val composerRegion = UIPlacementRegionID("core/composer.actions")
        val copy = UIPlacementID("core/message.copy")
        val attachments = UIPlacementID("core/composer.open-attachments")
        val model = UIPlacementID("core/composer.model")
        val plan = UIPlacementPlan(
            owner = owner,
            revision = UIPlacementRevision("rev-1"),
            scope = client,
            source = UIPlacementPlanSource(UIPlacementPlanSourceKind.Recommendation),
            planDigest = "plan-localized",
            changes = listOf(
                UIPlacementPlanChange(
                    key = "k-new-chat",
                    regionId = region,
                    id = safe,
                    leaf = UIPlacementLeaf.Visibility,
                    writeScope = client,
                    current = UIPlacementPlanValue(visibility = UIPlacementVisibility.Pinned),
                    target = UIPlacementPlanValue(visibility = UIPlacementVisibility.More),
                    state = UIPlacementPlanChangeState.Update,
                ),
                UIPlacementPlanChange(
                    key = "k-indent",
                    regionId = region,
                    leaf = UIPlacementLeaf.Indent,
                    writeScope = client,
                    current = UIPlacementPlanValue(indent = UIPlacementIndent(1, 1, UIPlacementIndentAnchor.Disclosure)),
                    target = UIPlacementPlanValue(indent = UIPlacementIndent(2, 4, UIPlacementIndentAnchor.Dot)),
                    state = UIPlacementPlanChangeState.Update,
                ),
                UIPlacementPlanChange(
                    key = "k-copy",
                    regionId = messageRegion,
                    id = copy,
                    leaf = UIPlacementLeaf.Visibility,
                    writeScope = client,
                    current = UIPlacementPlanValue(visibility = UIPlacementVisibility.Pinned),
                    target = UIPlacementPlanValue(visibility = UIPlacementVisibility.Hidden),
                    state = UIPlacementPlanChangeState.Update,
                ),
                UIPlacementPlanChange(
                    key = "k-attach",
                    regionId = composerRegion,
                    id = attachments,
                    leaf = UIPlacementLeaf.Visibility,
                    writeScope = client,
                    current = UIPlacementPlanValue(visibility = UIPlacementVisibility.Pinned),
                    target = UIPlacementPlanValue(visibility = UIPlacementVisibility.Hidden),
                    state = UIPlacementPlanChangeState.Update,
                ),
                UIPlacementPlanChange(
                    key = "k-slot",
                    regionId = composerRegion,
                    id = model,
                    leaf = UIPlacementLeaf.Slot,
                    writeScope = client,
                    current = UIPlacementPlanValue(slot = UIPlacementSlotID("in-composer")),
                    target = UIPlacementPlanValue(slot = UIPlacementSlotID("bottom-bar")),
                    state = UIPlacementPlanChangeState.Update,
                ),
                UIPlacementPlanChange(
                    key = "k-entry-variant",
                    regionId = composerRegion,
                    id = model,
                    leaf = UIPlacementLeaf.EntryVariant,
                    writeScope = client,
                    current = UIPlacementPlanValue(entryVariant = UIPlacementEntryVariantID("full")),
                    target = UIPlacementPlanValue(entryVariant = UIPlacementEntryVariantID("compact")),
                    state = UIPlacementPlanChangeState.Update,
                ),
            ),
            timelineChanges = listOf(
                UIPlacementTimelinePlanChange(
                    key = "k-timeline-patrol",
                    classId = UIPlacementTimelineClassID.PatrolFollowup,
                    writeScope = global,
                    current = UIPlacementTimelinePosition.Outside,
                    target = UIPlacementTimelinePosition.Inside,
                    state = UIPlacementPlanChangeState.New,
                ),
            ),
        )
        render(
            FakeEditor(
                snapshot = snapshot(),
                planProvider = { _, source ->
                    if (source.kind == UIPlacementPlanSourceKind.Recommendation) plan else null
                },
            ),
        )
        rule.waitForIdle()

        rule.onNodeWithText("Recommended layout updates").performClick()
        rule.onNodeWithText("New chat · Visibility").assertExists()
        rule.onNodeWithText("Copy · Visibility").assertExists()
        rule.onNodeWithText("Add attachments and quick messages · Visibility").assertExists()
        rule.onNodeWithText("Model · Placement").assertExists()
        rule.onNodeWithText("Model · Action style").assertExists()
        rule.onNodeWithText("Composer row → Bottom bar").assertExists()
        rule.onNodeWithText("Full name → Compact").assertExists()
        rule.onNodeWithText("Headings 2, messages 4 · Status dot", substring = true).assertExists()
        rule.onNodeWithText("Patrol follow-ups").assertExists()
        rule.onNodeWithText("On timeline → Background group").assertExists()

        rule.onNodeWithText("in-composer", substring = true).assertDoesNotExist()
        rule.onNodeWithText("bottom-bar", substring = true).assertDoesNotExist()
    }

    @Test fun ignoringSuppressesOnlyTheCurrentDigestAndNewRecommendationsResurface() {
        val editor = FakeEditor(
            snapshot = snapshot(digest = "digest-1", revision = "rev-1"),
            planProvider = { _, source ->
                if (source.kind == UIPlacementPlanSourceKind.Recommendation) {
                    defaultPlan(revision = "rev-1", digest = "plan-1")
                } else null
            },
        )
        render(editor)
        rule.waitForIdle()

        rule.onNodeWithContentDescription("Ignore this recommendation version").performClick()
        rule.waitForIdle()
        rule.onNodeWithText("Recommended layout updates").assertDoesNotExist()

        editor.emit(snapshot(digest = "digest-2", revision = "rev-1"))
        rule.waitForIdle()
        rule.onNodeWithText("Recommended layout updates").assertExists()
    }

    @Test fun tooLargeConflictAndUnknownOutcomesShowDistinctFeedbackAndReloadOnConflict() {
        val plan = defaultPlan()
        val editor = FakeEditor(
            snapshot = snapshot(),
            planProvider = { _, source ->
                if (source.kind == UIPlacementPlanSourceKind.Recommendation) plan else null
            },
        )
        render(editor)
        rule.waitForIdle()
        val initialFetches = editor.planRequests.size

        // Over-limit (413 too_large)
        editor.nextEditResult = UIPlacementEditResult.TooLarge
        rule.onNodeWithText("Recommended layout updates").performClick()
        rule.onNodeWithText("Apply selected").performClick()
        rule.waitForIdle()
        rule.onNodeWithText("Too many changes are selected. Clear some choices before applying.").assertExists()

        // Conflict (409 revision_conflict / plan_conflict) reloads plan
        editor.nextEditResult = UIPlacementEditResult.Conflict
        rule.onNodeWithText("Recommended layout updates").performClick()
        rule.onNodeWithText("Apply selected").performClick()
        rule.waitForIdle()
        rule.onNodeWithText("The layout has changed. Review the current choice and try again.").assertExists()
        assertEquals(initialFetches + 1, editor.planRequests.size)

        // Unknown outcome (Failed)
        editor.nextEditResult = UIPlacementEditResult.Failed
        rule.onNodeWithText("Recommended layout updates").performClick()
        rule.onNodeWithText("Apply selected").performClick()
        rule.waitForIdle()
        rule.onNodeWithText("Couldn't confirm the change. Review the current choice and try again.").assertExists()
    }
}
