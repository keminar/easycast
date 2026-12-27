package com.easycast.tv

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class SpeedPolicyTest {
    @Test
    fun clampsToAllowedRangeAndSanitizesNonFinite() {
        assertEquals(0.75f, SpeedPolicy.clamp(0.1f))
        assertEquals(1.0f, SpeedPolicy.clamp(9f))
        assertEquals(0.9f, SpeedPolicy.clamp(0.9f))
        assertEquals(1.0f, SpeedPolicy.clamp(Float.NaN))
        assertEquals(1.0f, SpeedPolicy.clamp(Float.POSITIVE_INFINITY))
    }

    @Test
    fun parsesClientValues() {
        assertEquals(0.85f, SpeedPolicy.parse(" 0.85 "))
        assertEquals(0.75f, SpeedPolicy.parse("0.75"))
        assertEquals(0.75f, SpeedPolicy.parse("0.2"))
        assertEquals(1.0f, SpeedPolicy.parse("99"))
        assertNull(SpeedPolicy.parse(null))
        assertNull(SpeedPolicy.parse(""))
        assertNull(SpeedPolicy.parse("fast"))
        assertNull(SpeedPolicy.parse("NaN"))
    }

    @Test
    fun stepsThroughPresetsWithinLimits() {
        assertEquals(0.8f, SpeedPolicy.next(0.75f, true))
        assertEquals(0.75f, SpeedPolicy.next(0.75f, false))
        assertEquals(1.0f, SpeedPolicy.next(1.0f, true))
        assertEquals(0.9f, SpeedPolicy.next(1.0f, false))
        assertEquals(0.85f, SpeedPolicy.next(0.87f, false))
        assertEquals(0.9f, SpeedPolicy.next(0.87f, true))
    }

    @Test
    fun formatsReadableLabel() {
        assertEquals("1x", SpeedPolicy.format(1.0f))
        assertEquals("0.75x", SpeedPolicy.format(0.75f))
        assertEquals("0.8x", SpeedPolicy.format(0.8f))
    }
}
