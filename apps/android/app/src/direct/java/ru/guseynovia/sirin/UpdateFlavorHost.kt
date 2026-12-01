package ru.guseynovia.sirin

import android.content.Context
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp

fun checkFlavorUpdatesOnStart(context: Context) {
    UpdateChecker.checkOnStart(context)
}

@Composable
fun FlavorUpdateDialogs() {
    val context = LocalContext.current
    val pendingRelease = UpdateChecker.pendingDialogRelease.value
    if (pendingRelease != null) {
        AlertDialog(
            onDismissRequest = { UpdateChecker.pendingDialogRelease.value = null },
            title = { Text("Доступно обновление", color = Brand.text) },
            text = {
                Text(
                    "Доступна версия ${pendingRelease.versionName}. Обновить?",
                    color = Brand.dim
                )
            },
            confirmButton = {
                TextButton(onClick = {
                    val r = pendingRelease
                    UpdateChecker.pendingDialogRelease.value = null
                    UpdateChecker.startDownloadAndInstall(context, r)
                }) {
                    Text("Скачать", color = Brand.cyberBlue)
                }
            },
            dismissButton = {
                Row {
                    TextButton(onClick = {
                        UpdateChecker.dismissVersion(context, pendingRelease.versionName)
                        UpdateChecker.pendingDialogRelease.value = null
                    }) {
                        Text("Не напоминать", color = Brand.dim)
                    }
                    TextButton(onClick = {
                        UpdateChecker.pendingDialogRelease.value = null
                    }) {
                        Text("Позже", color = Brand.dim)
                    }
                }
            }
        )
    }

    if (UpdateChecker.isDownloading.value) {
        val prog = UpdateChecker.downloadProgress.floatValue
        AlertDialog(
            onDismissRequest = {},
            title = { Text("Загрузка обновления…", color = Brand.text) },
            text = {
                Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text("Загрузка APK: ${(prog * 100).toInt()}%", color = Brand.dim)
                    LinearProgressIndicator(
                        progress = { prog },
                        modifier = Modifier.fillMaxWidth(),
                        color = Brand.cyberBlue,
                        trackColor = Brand.space
                    )
                }
            },
            confirmButton = {},
            dismissButton = {
                TextButton(onClick = { UpdateChecker.cancelDownload() }) {
                    Text("Отмена", color = Brand.dim)
                }
            }
        )
    }
}

@Composable
fun FlavorUpdateSettingsSection() {
    val context = LocalContext.current
    Spacer(modifier = Modifier.padding(top = 16.dp))
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .glassCard()
            .padding(16.dp),
        verticalArrangement = Arrangement.spacedBy(10.dp)
    ) {
        Row(
            modifier = Modifier.fillMaxWidth(),
            horizontalArrangement = Arrangement.SpaceBetween,
            verticalAlignment = Alignment.CenterVertically
        ) {
            Column {
                Text(
                    text = "Версия: ${appVersion(context)}",
                    color = Brand.text,
                    fontSize = 14.sp,
                    fontWeight = FontWeight.Medium
                )
                val statusText = when (val st = UpdateChecker.status.value) {
                    is UpdateChecker.CheckStatus.Idle -> "Нажмите для проверки"
                    is UpdateChecker.CheckStatus.Checking -> "Проверка обновлений…"
                    is UpdateChecker.CheckStatus.UpToDate -> "Обновлений нет (установлена последняя)"
                    is UpdateChecker.CheckStatus.Available -> "Доступна v${st.release.versionName}"
                    is UpdateChecker.CheckStatus.Downloading -> "Скачивание: ${(st.progress * 100).toInt()}% (${st.currentMb.toInt()} из ${st.totalMb.toInt()} МБ)"
                    is UpdateChecker.CheckStatus.ReadyToInstall -> "Загрузка завершена. Готово к установке."
                    is UpdateChecker.CheckStatus.Error -> "Ошибка: ${st.message}"
                }
                val statusColor = when (UpdateChecker.status.value) {
                    is UpdateChecker.CheckStatus.Available -> Brand.cyberBlue
                    is UpdateChecker.CheckStatus.Error -> Brand.neonRed
                    is UpdateChecker.CheckStatus.ReadyToInstall -> Brand.neonOrange
                    else -> Brand.dim
                }
                Text(
                    text = statusText,
                    color = statusColor,
                    fontSize = 12.sp
                )
            }
        }

        when (val st = UpdateChecker.status.value) {
            is UpdateChecker.CheckStatus.Available -> {
                GlassAccentButton(
                    text = "Скачать v${st.release.versionName}",
                    modifier = Modifier.fillMaxWidth(),
                    onClick = { UpdateChecker.startDownloadAndInstall(context, st.release) }
                )
            }
            is UpdateChecker.CheckStatus.ReadyToInstall -> {
                GlassAccentButton(
                    text = "Установить обновление",
                    modifier = Modifier.fillMaxWidth(),
                    onClick = { UpdateChecker.installApk(context, st.apkFile) }
                )
            }
            is UpdateChecker.CheckStatus.Downloading -> {
                LinearProgressIndicator(
                    progress = { st.progress },
                    modifier = Modifier.fillMaxWidth(),
                    color = Brand.cyberBlue,
                    trackColor = Brand.space
                )
                GlassButton(
                    text = "Отменить загрузку",
                    modifier = Modifier.fillMaxWidth(),
                    onClick = { UpdateChecker.cancelDownload() }
                )
            }
            else -> {
                GlassButton(
                    text = "Проверить обновления",
                    modifier = Modifier.fillMaxWidth(),
                    onClick = { UpdateChecker.checkManually(context) }
                )
            }
        }
    }
}
