package persona.module.knowledge.recording

import androidx.compose.foundation.background
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.text.selection.SelectionContainer
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.layout.Layout
import androidx.compose.ui.layout.layout
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Constraints
import persona.core.designsystem.JButton
import persona.core.designsystem.JButtonKind
import persona.core.designsystem.JButtonSize
import persona.core.designsystem.JNotice
import persona.core.designsystem.PersonaTheme
import persona.core.designsystem.Status
import persona.core.designsystem.Tokens
import persona.core.designsystem.icons.PersonaIcons
import persona.core.designsystem.rememberCopy
import persona.module.knowledge.R
import kotlinx.coroutines.delay

/** How long the "Copied" confirmation stays visible. */
private const val COPY_CONFIRM_MILLIS = 2_000L

/**
 * Structured manual callback setup card shown when the hub refuses calendar authorization with `manual=true`
 * (#39762). Copies the callback address verbatim, opens the developer console, and continues with the one-time
 * authorize URL (or requests a fresh link when the hub omitted it). When [grant] has no valid callback address the
 * wording is generic and the address block is hidden (review boundary P3).
 */
@Composable
internal fun ManualCalendarGrantCard(
    grant: ManualCalendarGrant,
    providerName: String,
    busy: Boolean,
    failed: Boolean,
    onOpenConsole: (String) -> Unit,
    onContinue: () -> Unit,
    testTagPrefix: String,
    modifier: Modifier = Modifier,
) {
    val palette = PersonaTheme.palette
    val shape = PersonaTheme.shapes.controlShape
    val copy = rememberCopy()
    var copied by remember { mutableStateOf(false) }
    LaunchedEffect(copied) {
        if (copied) {
            delay(COPY_CONFIRM_MILLIS)
            copied = false
        }
    }

    Column(
        modifier = modifier
            .fillMaxWidth()
            .clip(shape)
            .background(palette.sunken)
            .padding(Tokens.Space.m)
            .testTag("$testTagPrefix-card"),
        verticalArrangement = Arrangement.spacedBy(Tokens.Space.s),
    ) {
        Text(
            text = stringResource(
                if (grant.hasCallbackAddress) {
                    R.string.knowledge_ui_grant_manual_title
                } else {
                    R.string.knowledge_ui_grant_manual_title_generic
                },
                providerName,
            ),
            style = PersonaTheme.type.bodyStrong,
            color = palette.ink,
            maxLines = 2,
            overflow = TextOverflow.Ellipsis,
        )
        Text(
            text = stringResource(
                if (grant.hasCallbackAddress) {
                    R.string.knowledge_ui_grant_manual_detail
                } else {
                    R.string.knowledge_ui_grant_manual_detail_generic
                },
                providerName,
            ),
            style = PersonaTheme.type.caption,
            color = palette.ink2,
            maxLines = 4,
            overflow = TextOverflow.Ellipsis,
        )
        grant.message?.takeIf { it.isNotBlank() }?.let { message ->
            Text(
                text = message,
                style = PersonaTheme.type.caption,
                color = palette.ink2,
                maxLines = 4,
                overflow = TextOverflow.Ellipsis,
            )
        }

        if (grant.hasCallbackAddress) {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(Tokens.Space.s),
            ) {
                SelectionContainer(modifier = Modifier.weight(1f)) {
                    Text(
                        text = grant.redirectUri.orEmpty(),
                        style = PersonaTheme.type.caption,
                        color = palette.ink,
                        maxLines = 3,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.testTag("$testTagPrefix-redirect"),
                    )
                }
                JButton(
                    text = stringResource(
                        if (copied) R.string.knowledge_ui_grant_manual_copied
                        else R.string.knowledge_ui_grant_manual_copy,
                    ),
                    onClick = {
                        grant.redirectUri?.let { uri ->
                            // The shared action owns the clipboard write and success/failure feedback; the inline
                            // "Copied" state follows its result so a refusal never claims success (#43278 P2).
                            if (copy(uri, null)) copied = true
                        }
                    },
                    kind = JButtonKind.Secondary,
                    size = JButtonSize.Small,
                    icon = if (copied) PersonaIcons.done else PersonaIcons.copy,
                    modifier = Modifier.testTag("$testTagPrefix-copy"),
                )
            }
        }

        if (grant.hasConsole) {
            StackingGrantActions(
                leading = {
                    JButton(
                        text = stringResource(R.string.knowledge_ui_grant_manual_console),
                        onClick = { grant.consoleUrl?.let(onOpenConsole) },
                        kind = JButtonKind.Secondary,
                        size = JButtonSize.Small,
                        icon = PersonaIcons.openExternal,
                        modifier = Modifier.testTag("$testTagPrefix-console"),
                    )
                },
                trailing = {
                    JButton(
                        text = stringResource(
                            if (grant.hasAuthorize) R.string.knowledge_ui_grant_manual_continue
                            else R.string.knowledge_ui_grant_manual_get_link,
                            providerName,
                        ),
                        onClick = onContinue,
                        kind = JButtonKind.Primary,
                        size = JButtonSize.Small,
                        loading = busy,
                        modifier = Modifier.testTag("$testTagPrefix-continue"),
                    )
                },
            )
        } else {
            Row(
                modifier = Modifier.fillMaxWidth(),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(Tokens.Space.s),
            ) {
                JButton(
                    text = stringResource(
                        if (grant.hasAuthorize) R.string.knowledge_ui_grant_manual_continue
                        else R.string.knowledge_ui_grant_manual_get_link,
                        providerName,
                    ),
                    onClick = onContinue,
                    kind = JButtonKind.Primary,
                    size = JButtonSize.Small,
                    loading = busy,
                    modifier = Modifier.testTag("$testTagPrefix-continue"),
                )
            }
        }

        if (failed) {
            JNotice(
                text = stringResource(R.string.knowledge_ui_grant_manual_failed),
                status = Status.NeedsYou,
                modifier = Modifier.testTag("$testTagPrefix-error"),
            )
        }
    }
}

/**
 * Two manual-grant actions kept in one row while both labels fit whole; otherwise stacked vertically with the leading
 * action on top and each button across the row. The decision is measured from the labels' intrinsic widths, not the text
 * size (DESIGN_SYSTEM.md 1.2 rule 3 and 3.7 `StackingButtonRow`; the Android counterpart of that pattern).
 */
@Composable
private fun StackingGrantActions(
    leading: @Composable () -> Unit,
    trailing: @Composable () -> Unit,
    modifier: Modifier = Modifier,
) {
    val gap = Tokens.Space.s
    Layout(
        content = {
            leading()
            trailing()
        },
        modifier = modifier.fillMaxWidth(),
    ) { measurables, constraints ->
        val gapPx = gap.roundToPx()
        val available = constraints.maxWidth
        val loose = constraints.copy(minWidth = 0, minHeight = 0)
        val leadingWidth = measurables[0].maxIntrinsicWidth(Constraints.Infinity)
        val trailingWidth = measurables[1].maxIntrinsicWidth(Constraints.Infinity)
        if (available == Constraints.Infinity || leadingWidth + trailingWidth + gapPx <= available) {
            val rowWidth = if (available == Constraints.Infinity) {
                leadingWidth + gapPx + trailingWidth
            } else {
                available
            }
            val leadingPlaceable = measurables[0].measure(loose.copy(maxWidth = leadingWidth))
            val trailingPlaceable = measurables[1].measure(loose.copy(maxWidth = trailingWidth))
            val height = maxOf(leadingPlaceable.height, trailingPlaceable.height)
            layout(rowWidth, height) {
                leadingPlaceable.placeRelative(0, (height - leadingPlaceable.height) / 2)
                trailingPlaceable.placeRelative(
                    leadingPlaceable.width + gapPx,
                    (height - trailingPlaceable.height) / 2,
                )
            }
        } else {
            val fullWidth = loose.copy(minWidth = available, maxWidth = available)
            val leadingPlaceable = measurables[0].measure(fullWidth)
            val trailingPlaceable = measurables[1].measure(fullWidth)
            val height = leadingPlaceable.height + gapPx + trailingPlaceable.height
            layout(available, height) {
                leadingPlaceable.placeRelative(0, 0)
                trailingPlaceable.placeRelative(0, leadingPlaceable.height + gapPx)
            }
        }
    }
}
