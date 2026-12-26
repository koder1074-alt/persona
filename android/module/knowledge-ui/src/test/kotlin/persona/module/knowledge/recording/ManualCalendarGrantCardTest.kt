package persona.module.knowledge.recording

import android.content.ClipboardManager
import android.content.Context
import androidx.activity.ComponentActivity
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.ui.test.assertIsDisplayed
import androidx.compose.ui.test.junit4.createAndroidComposeRule
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.test.ext.junit.runners.AndroidJUnit4
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.annotation.Config
import org.robolectric.annotation.GraphicsMode
import persona.core.designsystem.AppFeedback
import persona.core.designsystem.AppStyle
import persona.core.designsystem.FeedbackStyle
import persona.core.designsystem.LocalAppFeedback
import persona.core.designsystem.PersonaTheme

@RunWith(AndroidJUnit4::class)
@GraphicsMode(GraphicsMode.Mode.NATIVE)
class ManualCalendarGrantCardTest {

    @get:Rule val rule = createAndroidComposeRule<ComponentActivity>()

    private class RecordingFeedback : AppFeedback {
        val messages = mutableListOf<String>()
        override fun failure(error: Throwable, operation: Boolean): Boolean = false
        override fun notice(message: String): Boolean {
            messages += message
            return true
        }
        override fun notice(message: String, style: FeedbackStyle): Boolean {
            messages += message
            return true
        }
    }

    private fun grant(redirect: String? = "https://hub.example/lark-oauth") = ManualCalendarGrant(
        message = null,
        redirectUri = redirect,
        consoleUrl = "https://console.example",
        authorizeUrl = "https://auth.example?state=one-time",
        expiresAtMillis = 1_000_000_000_000L,
    )

    private fun renderCard(
        feedback: AppFeedback? = null,
        redirect: String? = "https://hub.example/lark-oauth",
    ) {
        rule.setContent {
            PersonaTheme(darkTheme = false, reduceMotion = true, style = AppStyle.Glass) {
                if (feedback != null) {
                    CompositionLocalProvider(LocalAppFeedback provides feedback) {
                        ManualCalendarGrantCard(
                            grant = grant(redirect),
                            providerName = "Feishu",
                            busy = false,
                            failed = false,
                            onOpenConsole = {},
                            onContinue = {},
                            testTagPrefix = "card",
                        )
                    }
                } else {
                    ManualCalendarGrantCard(
                        grant = grant(redirect),
                        providerName = "Feishu",
                        busy = false,
                        failed = false,
                        onOpenConsole = {},
                        onContinue = {},
                        testTagPrefix = "card",
                    )
                }
            }
        }
    }

    private data class Bounds(
        val left: Float,
        val top: Float,
        val right: Float,
        val bottom: Float,
        val width: Float,
    )

    private fun bounds(tag: String): Bounds {
        val rect = rule.onNodeWithTag(tag).fetchSemanticsNode().boundsInRoot
        return Bounds(
            rect.left.toFloat(),
            rect.top.toFloat(),
            rect.right.toFloat(),
            rect.bottom.toFloat(),
            rect.width.toFloat(),
        )
    }

    @Test
    @Config(sdk = [35], qualifiers = "en-w360dp-h780dp-xhdpi")
    fun copyCallbackAddressWritesClipboardAndShowsCopied() {
        renderCard()
        rule.onNodeWithTag("card-copy").assertIsDisplayed().performClick()
        rule.waitForIdle()

        val clipboard = rule.activity.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        assertEquals(
            "https://hub.example/lark-oauth",
            clipboard.primaryClip?.getItemAt(0)?.text?.toString(),
        )
        rule.onNodeWithText("Copied").assertIsDisplayed()
    }

    @Test
    @Config(sdk = [35], qualifiers = "en-w360dp-h780dp-xhdpi")
    fun oversizedCallbackAddressIsRefusedBySharedActionAndReportsFailure() {
        val feedback = RecordingFeedback()
        // Longer than the shared clipboard guard, so rememberCopy refuses before touching the clipboard.
        val oversized = "https://example.com/" + "a".repeat(263_000)
        renderCard(feedback = feedback, redirect = oversized)

        rule.onNodeWithTag("card-copy").assertIsDisplayed().performClick()
        rule.waitForIdle()

        assertTrue(feedback.messages.any { it.contains("too large", ignoreCase = true) })
        rule.onNodeWithText("Copied").assertDoesNotExist()
        val clipboard = rule.activity.getSystemService(Context.CLIPBOARD_SERVICE) as ClipboardManager
        assertNull(clipboard.primaryClip)
    }

    @Test
    @Config(sdk = [35], qualifiers = "en-w720dp-h780dp-xhdpi")
    fun actionsStaySideBySideWhenBothLabelsFit() {
        renderCard()
        val consoleBounds = bounds("card-console")
        val continueBounds = bounds("card-continue")

        assertTrue(
            "console should lead the continue button on one row: $consoleBounds vs $continueBounds",
            consoleBounds.right <= continueBounds.left + 1f,
        )
        assertEquals(
            "buttons share one row",
            consoleBounds.top,
            continueBounds.top,
            8f,
        )
        rule.onNodeWithText("Open developer console").assertIsDisplayed()
        rule.onNodeWithText("Feishu to authorize", substring = true).assertIsDisplayed()
    }

    @Test
    @Config(sdk = [35], qualifiers = "en-w360dp-h1400dp-xhdpi")
    fun actionsStackVerticallyOnNarrowScreenAndSpanTheWidth() {
        renderCard()
        val consoleBounds = bounds("card-console")
        val continueBounds = bounds("card-continue")

        assertTrue(
            "continue should stack below the console button: $consoleBounds vs $continueBounds",
            continueBounds.top > consoleBounds.bottom,
        )
        // Stacked buttons each span the card's content width instead of being clipped.
        assertEquals(continueBounds.width, consoleBounds.width, 2f)
        assertEquals(continueBounds.left, consoleBounds.left, 2f)
        assertEquals(continueBounds.right, consoleBounds.right, 2f)
        rule.onNodeWithText("Open developer console").assertIsDisplayed()
        rule.onNodeWithText("Feishu to authorize", substring = true).assertIsDisplayed()
    }

    @Test
    @Config(sdk = [35], qualifiers = "en-w360dp-h1400dp-xhdpi", fontScale = 2f)
    fun actionsStackVerticallyAtLargeFontScale() {
        renderCard()
        val consoleBounds = bounds("card-console")
        val continueBounds = bounds("card-continue")

        assertTrue(
            "continue should stack below the console button at large font: $consoleBounds vs $continueBounds",
            continueBounds.top > consoleBounds.bottom,
        )
        assertEquals(continueBounds.width, consoleBounds.width, 2f)
        rule.onNodeWithText("Open developer console").assertIsDisplayed()
        rule.onNodeWithText("Feishu to authorize", substring = true).assertIsDisplayed()
    }
}
