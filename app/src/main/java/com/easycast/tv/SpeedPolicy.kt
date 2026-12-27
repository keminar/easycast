package com.easycast.tv

/** Playback speed limits and preset steps shared by the TV API, the remote and the web pages. */
object SpeedPolicy {
    const val MIN = 0.75f
    const val MAX = 1.0f
    const val NORMAL = 1.0f

    val STEPS = floatArrayOf(0.75f, 0.8f, 0.85f, 0.9f, 1.0f)

    fun clamp(speed: Float): Float =
        if (speed.isNaN() || speed.isInfinite()) NORMAL else speed.coerceIn(MIN, MAX)

    /** Parse a speed sent by a client; null when missing or not a number. */
    fun parse(raw: String?): Float? = raw?.trim()?.toFloatOrNull()?.let {
        if (it.isNaN() || it.isInfinite()) null else clamp(it)
    }

    /** Next preset step up or down, staying within the limits. */
    fun next(current: Float, up: Boolean): Float {
        val c = clamp(current)
        if (up) return STEPS.firstOrNull { it > c + 0.001f } ?: MAX
        return STEPS.lastOrNull { it < c - 0.001f } ?: MIN
    }

    fun format(speed: Float): String {
        val s = clamp(speed)
        return if (s == s.toInt().toFloat()) "${s.toInt()}x" else "${s}x"
    }
}
