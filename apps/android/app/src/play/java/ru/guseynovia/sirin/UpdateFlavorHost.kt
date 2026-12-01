package ru.guseynovia.sirin

import android.content.Context
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.runtime.Composable
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp

/**
 * Play-сборка: обновления управляются только Google Play.
 * В этой сборке физически отсутствуют ссылки на GitHub Releases и установка APK.
 */
@Suppress("UNUSED_PARAMETER")
fun checkFlavorUpdatesOnStart(context: Context) = Unit

@Composable
fun FlavorUpdateDialogs() = Unit

@Composable
fun FlavorUpdateSettingsSection() {
    Spacer(modifier = Modifier.padding(top = 16.dp))
    UpdateRow(modifier = Modifier.fillMaxWidth())
}
