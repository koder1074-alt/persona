package persona.module.knowledge.recording

import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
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
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.text.style.TextOverflow
import persona.core.designsystem.JButton
import persona.core.designsystem.JButtonKind
import persona.core.designsystem.JButtonSize
import persona.core.designsystem.JNotice
import persona.core.designsystem.PersonaTheme
import persona.core.designsystem.Status
import persona.core.designsystem.Tokens
import persona.core.designsystem.icons.PersonaIcons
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
    val context = LocalContext.current
    val clipboard = remember(context) {
        context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
    }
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
                            clipboard?.setPrimaryClip(ClipData.newPlainText("persona-callback-uri", uri))
                            copied = true
                        }
                    },
                    kind = JButtonKind.Secondary,
                    size = JButtonSize.Small,
                    icon = if (copied) PersonaIcons.done else PersonaIcons.copy,
                    modifier = Modifier.testTag("$testTagPrefix-copy"),
                )
            }
        }

        Row(
            modifier = Modifier.fillMaxWidth(),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.spacedBy(Tokens.Space.s),
        ) {
            if (grant.hasConsole) {
                JButton(
                    text = stringResource(R.string.knowledge_ui_grant_manual_console),
                    onClick = { grant.consoleUrl?.let(onOpenConsole) },
                    kind = JButtonKind.Secondary,
                    size = JButtonSize.Small,
                    icon = PersonaIcons.openExternal,
                    modifier = Modifier.testTag("$testTagPrefix-console"),
                )
            }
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

        if (failed) {
            JNotice(
                text = stringResource(R.string.knowledge_ui_grant_manual_failed),
                status = Status.NeedsYou,
                modifier = Modifier.testTag("$testTagPrefix-error"),
            )
        }
    }
}
