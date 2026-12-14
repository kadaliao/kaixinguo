package com.github.kadaliao.kaixinguo.internal.loopback

import android.security.NetworkSecurityPolicy

fun makeLoopback(): Loopback = Policy()

private class Policy : Loopback {
    override fun permitted(): Boolean =
        NetworkSecurityPolicy.getInstance().isCleartextTrafficPermitted("127.0.0.1")
}
