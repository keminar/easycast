package com.easycast.tv

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class VideoOutputPolicyTest {
    @Test
    fun usesTextureOutputOnTheAffectedFirmware() {
        assertTrue(usesBraviaTextureOutput("Sony", "BRAVIA_ATV3_4K", "mt5891", 26))
    }

    @Test
    fun leavesOtherConfigurationsOnSurfaceView() {
        assertFalse(usesBraviaTextureOutput("Sony", "BRAVIA_ATV2", "mt5891", 26))
        assertFalse(usesBraviaTextureOutput("Sony", "BRAVIA_ATV3_4K", "mt5895", 26))
        assertFalse(usesBraviaTextureOutput("Sony", "BRAVIA_ATV3_4K", "mt5891", 28))
        assertFalse(usesBraviaTextureOutput("Other", "BRAVIA_ATV3_4K", "mt5891", 26))
    }
}
