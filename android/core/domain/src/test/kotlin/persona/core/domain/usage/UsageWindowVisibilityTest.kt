package persona.core.domain.usage

import java.io.File
import java.time.Instant
import kotlinx.serialization.json.Json
import kotlinx.serialization.json.decodeFromJsonElement
import kotlinx.serialization.json.jsonObject
import kotlinx.serialization.json.jsonPrimitive
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import persona.core.contracts.api.UsageAccount

class UsageWindowVisibilityTest {
    @Test fun sharedWindowPolicy() {
        val file = File(System.getProperty("persona.repo.root"), "spec/fixtures/usage-windows/visibility.json")
        val fixture = Json.parseToJsonElement(file.readText()).jsonObject
        val now = Instant.parse(fixture.getValue("now").jsonPrimitive.content)
        val accounts = Json.decodeFromJsonElement<List<UsageAccount>>(fixture.getValue("accounts"))
        val visible = Json.decodeFromJsonElement<List<String>>(fixture.getValue("visible"))
        val live = liveAccounts(accounts, now)
        assertEquals(visible, live.map { it.id })
        assertEquals(listOf(100.0, 0.0), live.flatMap { it.windows }.map { it.usedPercent })
        assertTrue(liveAccounts(accounts, now.minusSeconds(1)).any { it.id == "expired" })
        val legacy = accounts.first { it.id == "expired" }.copy(hideStaleWindows = false)
        assertEquals(legacy.windows, liveAccounts(listOf(legacy), now).single().windows)
    }
}
