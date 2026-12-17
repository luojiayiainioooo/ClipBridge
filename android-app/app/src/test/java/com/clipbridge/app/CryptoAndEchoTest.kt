package com.clipbridge.app

import com.clipbridge.app.data.CryptoUtil
import com.clipbridge.app.data.EchoGuard
import org.junit.Assert.*
import org.junit.Test

class CryptoAndEchoTest {

    @Test
    fun testCryptoHmacAndHash() {
        val h16 = CryptoUtil.deviceIdHash16("redmi-test-01")
        assertEquals(16, h16.length)
        val sig1 = CryptoUtil.hmacSha256Hex("secret", "redmi:1700000000:abcd")
        val sig2 = CryptoUtil.hmacSha256Hex("secret", "redmi:1700000000:abcd")
        assertEquals(64, sig1.length)
        assertEquals(sig1, sig2)
        val clipH = CryptoUtil.clipHash("text", "hello".toByteArray())
        assertEquals(64, clipH.length)
    }

    @Test
    fun testEchoGuard() {
        val h = CryptoUtil.clipHash("text", "echo-test".toByteArray())
        assertFalse(EchoGuard.shouldSuppress(h))
        EchoGuard.markApplied(h)
        assertTrue(EchoGuard.shouldSuppress(h))
    }
}
