import { SirinFeather } from './sirin-feather.js';
import * as App from '../bindings/sirin/desktop/app';
import { Events } from '@wailsio/runtime';

const canvas = document.getElementById('feather') as HTMLCanvasElement;
const feather = new SirinFeather(canvas, 'disconnected');

const statusLabel = document.getElementById('status-label')!;
const stateText = document.getElementById('state-text')!;
const statusPill = document.getElementById('status-pill');
const transportText = document.getElementById('transport-text')!;
const connectBtn = document.getElementById('connect-btn') as HTMLButtonElement;
const logsToggleBtn = document.getElementById('logs-toggle-btn');
const closeLogsBtn = document.getElementById('close-logs-btn');
const logDrawer = document.getElementById('log-drawer');
const logOutput = document.getElementById('log-output');

let currentState = 'disconnected';
const logLines: string[] = [];

function parseLines(text: string): string[] {
    return text.split('\n').map(s => s.trim()).filter(s => s.length > 0);
}

function appendLog(line: string) {
    if (!line) return;
    logLines.push(line);
    if (logLines.length > 200) {
        logLines.splice(0, logLines.length - 200);
    }
    if (logOutput) {
        logOutput.textContent = logLines.join('\n');
        logOutput.scrollTop = logOutput.scrollHeight;
    }
}

function updatePill(state: string, winner?: string) {
    if (!statusPill) return;
    statusPill.classList.remove('is-sleep', 'is-vpn', 'is-zapret');
    if (state !== 'connected') {
        statusPill.textContent = state === 'connecting' ? 'Handshake...' : 'Sleep';
        statusPill.classList.add('is-sleep');
        return;
    }
    if (winner && winner.toLowerCase().includes('zapret')) {
        statusPill.textContent = 'Zapret 2';
        statusPill.classList.add('is-zapret');
    } else {
        statusPill.textContent = 'Active VPN';
        statusPill.classList.add('is-vpn');
    }
}

function setUpdateMessage(accentText: string, color: string, bold: boolean, suffixText = '') {
    updateMessage.textContent = '';
    const span = document.createElement('span');
    span.style.color = color;
    if (bold) span.style.fontWeight = 'bold';
    span.textContent = accentText;
    updateMessage.appendChild(span);
    if (suffixText) {
        updateMessage.appendChild(document.createTextNode(suffixText));
    }
}

let connectBusy = false;

connectBtn.addEventListener('click', async () => {
    if (connectBusy) return;
    connectBusy = true;
    connectBtn.disabled = true;
    try {
        if (currentState === 'connected' || currentState === 'connecting') {
            await App.Disconnect();
        } else if (currentState === 'disconnected' || currentState === 'error') {
            const key = await App.GetKey();
            if (!key) {
                openSettings();
                return;
            }
            await App.Connect(key);
        }
    } catch (e: any) {
        const msg = e?.message || String(e);
        appendLog(`Ошибка: ${msg}`);
        applyStateUI('error', msg);
    } finally {
        connectBusy = false;
        connectBtn.disabled = false;
    }
});

function applyStateUI(state: string, errorMsg?: string) {
    currentState = state;
    feather.setState(state);

    switch (state) {
        case 'disconnected':
            statusLabel.textContent = 'Отключено';
            stateText.textContent = 'Не подключено';
            connectBtn.textContent = 'Подключить';
            connectBtn.classList.remove('danger');
            transportText.textContent = '';
            updatePill('disconnected');
            break;
        case 'connecting':
            statusLabel.textContent = 'Подключение...';
            stateText.textContent = 'Подключение...';
            connectBtn.textContent = 'Отмена';
            connectBtn.classList.add('danger');
            updatePill('connecting');
            break;
        case 'connected':
            statusLabel.textContent = 'Защищено';
            stateText.textContent = 'Защищено';
            connectBtn.textContent = 'Отключить';
            connectBtn.classList.add('danger');
            break;
        case 'error':
            statusLabel.textContent = 'Ошибка';
            stateText.textContent = errorMsg || 'Ошибка';
            connectBtn.textContent = 'Повторить';
            connectBtn.classList.remove('danger');
            updatePill('error');
            break;
    }
}

function handleStateUpdate(payload: any) {
    const state = payload?.state || 'disconnected';
    applyStateUI(state, payload?.error);
    if (state === 'connected') {
        refreshStatus();
    }
}

Events.On('vpn:state', (ev: any) => {
    handleStateUpdate(ev?.data !== undefined ? ev.data : ev);
});

Events.On('vpn:log', (ev: any) => {
    const data = ev?.data !== undefined ? ev.data : ev;
    const msg = data?.message || (typeof data === 'string' ? data : JSON.stringify(data));
    appendLog(msg);
});

async function refreshStatus() {
    try {
        const status = await App.GetStatus();
        if (status) {
            const st = status.state || currentState;
            applyStateUI(st);
            transportText.textContent = status.winner ? `via ${status.winner}` : '';
            updatePill(st, status.winner);
        }
    } catch (e) {
        console.error('GetStatus error:', e);
    }
}

async function toggleLogs(show?: boolean) {
    if (!logDrawer) return;
    const shouldShow = show !== undefined ? show : logDrawer.style.display === 'none';
    logDrawer.style.display = shouldShow ? 'flex' : 'none';
    if (shouldShow && logLines.length === 0) {
        try {
            const history = await App.GetLogs();
            if (Array.isArray(history)) {
                history.forEach((line: string) => appendLog(line));
            }
        } catch (e) {
            console.error('GetLogs error:', e);
        }
    }
}

if (logsToggleBtn) {
    logsToggleBtn.addEventListener('click', () => toggleLogs());
}
if (closeLogsBtn) {
    closeLogsBtn.addEventListener('click', () => toggleLogs(false));
}

// Настройки
let currentLatestUpdate: any = null;

async function openSettings() {
    const dialog = document.getElementById('settings-dialog') as HTMLDialogElement;

    try {
        const ver = await App.GetAppVersion();
        const verLabel = document.getElementById('app-version-label');
        if (verLabel && ver) verLabel.textContent = `Версия: ${ver}`;
    } catch (e) {
        console.error('GetAppVersion error:', e);
    }

    try {
        const key = await App.GetKey();
        (document.getElementById('key-input') as HTMLInputElement).value = key || '';
    } catch (e) {
        console.error('GetKey error:', e);
    }

    try {
        const cfg: any = await App.GetRoutingConfig();
        if (cfg) {
            const autoToggle = document.getElementById('autoconnect-toggle') as HTMLInputElement;
            if (autoToggle) autoToggle.checked = Boolean(cfg.auto_connect);

            const ksToggle = document.getElementById('killswitch-toggle') as HTMLInputElement;
            if (ksToggle) ksToggle.checked = cfg.kill_switch !== false;

            const ruToggle = document.getElementById('rudirect-toggle') as HTMLInputElement;
            if (ruToggle) ruToggle.checked = cfg.ru_direct !== false;

            const mode = cfg.split_mode || 'bypass';
            const radio = document.querySelector(`input[name="split-mode"][value="${mode}"]`) as HTMLInputElement;
            if (radio) radio.checked = true;

            const domainsInput = document.getElementById('domains-input') as HTMLTextAreaElement;
            if (domainsInput) domainsInput.value = (cfg.split_domains || []).join('\n');

            const cidrsInput = document.getElementById('cidrs-input') as HTMLTextAreaElement;
            if (cidrsInput) cidrsInput.value = (cfg.split_cidrs || []).join('\n');

            const wlToggle = document.getElementById('whitelist-enabled-toggle') as HTMLInputElement;
            if (wlToggle) wlToggle.checked = Boolean(cfg.whitelist_enabled);

            const wlMode = document.getElementById('whitelist-mode-select') as HTMLSelectElement;
            if (wlMode) wlMode.value = cfg.whitelist_mode === 'always' ? 'always' : 'auto';

            const vkInput = document.getElementById('vk-hashes-input') as HTMLTextAreaElement;
            if (vkInput) vkInput.value = (cfg.vk_hashes || []).join('\n');

            const dionInput = document.getElementById('dion-slugs-input') as HTMLTextAreaElement;
            if (dionInput) dionInput.value = (cfg.dion_slugs || []).join('\n');

            const ddInput = document.getElementById('deaddrop-urls-input') as HTMLTextAreaElement;
            if (ddInput) ddInput.value = (cfg.dead_drop_urls || []).join('\n');
        }
    } catch (e) {
        console.error('GetRoutingConfig error:', e);
    }

    dialog.showModal();
}

const clearKeyBtn = document.getElementById('clear-key-btn');
if (clearKeyBtn) {
    clearKeyBtn.addEventListener('click', async () => {
        const keyInput = document.getElementById('key-input') as HTMLInputElement;
        if (keyInput) keyInput.value = '';
        await App.ClearKey();
        statusLabel.textContent = 'Ключ удалён';
    });
}

// Проверка обновлений десктопа
const checkUpdateBtn = document.getElementById('check-update-btn') as HTMLButtonElement;
const updateBox = document.getElementById('update-box') as HTMLDivElement;
const updateMessage = document.getElementById('update-message') as HTMLDivElement;
const updateNotes = document.getElementById('update-notes') as HTMLDivElement;
const applyUpdateBtn = document.getElementById('apply-update-btn') as HTMLButtonElement;

if (checkUpdateBtn) {
    checkUpdateBtn.addEventListener('click', async () => {
        checkUpdateBtn.disabled = true;
        checkUpdateBtn.textContent = 'Проверка...';
        updateBox.style.display = 'block';
        updateMessage.textContent = 'Поиск обновлений на GitHub...';
        updateMessage.style.color = 'var(--m-dim)';
        updateNotes.style.display = 'none';
        applyUpdateBtn.style.display = 'none';

        try {
            const info: any = await App.CheckForUpdate();
            checkUpdateBtn.disabled = false;
            checkUpdateBtn.textContent = 'Проверить';

            if (!info) {
                updateMessage.textContent = 'Не удалось получить данные об обновлениях';
                return;
            }

            if (info.available) {
                currentLatestUpdate = info;
                setUpdateMessage(
                    `Доступна версия ${info.latest_version}`,
                    '#5cb85c',
                    true,
                    ` (текущая: ${info.current_version})`
                );
                if (info.release_notes) {
                    updateNotes.textContent = info.release_notes;
                    updateNotes.style.display = 'block';
                }
                applyUpdateBtn.textContent = `Обновить до v${info.latest_version}`;
                applyUpdateBtn.style.display = 'block';
            } else {
                setUpdateMessage(`✓ У вас актуальная версия (${info.current_version})`, '#5cb85c', false);
            }
        } catch (e: any) {
            checkUpdateBtn.disabled = false;
            checkUpdateBtn.textContent = 'Проверить';
            updateMessage.textContent = `Ошибка проверки: ${e?.message || e}`;
            updateMessage.style.color = '#d9534f';
        }
    });
}

if (applyUpdateBtn) {
    applyUpdateBtn.addEventListener('click', async () => {
        if (!currentLatestUpdate?.download_url) return;
        applyUpdateBtn.disabled = true;
        applyUpdateBtn.textContent = 'Загрузка и установка...';
        updateMessage.textContent = 'Загрузка новой версии и подготовка перезапуска...';
        updateMessage.style.color = 'var(--m-text)';

        try {
            await App.InstallUpdate(currentLatestUpdate.download_url);
            setUpdateMessage('✓ Обновление установлено! Перезапуск...', '#5cb85c', true);
        } catch (e: any) {
            applyUpdateBtn.disabled = false;
            applyUpdateBtn.textContent = 'Повторить обновление';
            updateMessage.textContent = `Ошибка установки: ${e?.message || e}`;
            updateMessage.style.color = '#d9534f';
        }
    });
}

document.getElementById('settings-btn')!.addEventListener('click', openSettings);
document.getElementById('close-settings')!.addEventListener('click', () => {
    (document.getElementById('settings-dialog') as HTMLDialogElement).close();
});

document.getElementById('save-settings')!.addEventListener('click', async () => {
    const key = (document.getElementById('key-input') as HTMLInputElement).value.trim();
    if (key.length > 0 && key.length !== 36) {
        alert('UUID должен быть 36 символов (или оставьте пустым)');
        return;
    }

    const autoToggle = document.getElementById('autoconnect-toggle') as HTMLInputElement;
    const autoConnect = autoToggle ? autoToggle.checked : false;

    const ksToggle = document.getElementById('killswitch-toggle') as HTMLInputElement;
    const killSwitch = ksToggle ? ksToggle.checked : true;

    const ruToggle = document.getElementById('rudirect-toggle') as HTMLInputElement;
    const ruDirect = ruToggle ? ruToggle.checked : true;

    const selectedRadio = document.querySelector('input[name="split-mode"]:checked') as HTMLInputElement;
    const splitMode = selectedRadio ? selectedRadio.value : 'bypass';

    const domains = parseLines((document.getElementById('domains-input') as HTMLTextAreaElement).value);
    const cidrs = parseLines((document.getElementById('cidrs-input') as HTMLTextAreaElement).value);

    const wlEnabled = (document.getElementById('whitelist-enabled-toggle') as HTMLInputElement)?.checked || false;
    const wlMode = (document.getElementById('whitelist-mode-select') as HTMLSelectElement)?.value || 'auto';
    const vkHashes = parseLines((document.getElementById('vk-hashes-input') as HTMLTextAreaElement)?.value || '');
    const dionSlugs = parseLines((document.getElementById('dion-slugs-input') as HTMLTextAreaElement)?.value || '');
    const deadDropURLs = parseLines((document.getElementById('deaddrop-urls-input') as HTMLTextAreaElement)?.value || '');

    if (key) {
        await App.SaveKey(key);
    } else {
        await App.ClearKey();
    }
    await App.SaveBehaviorConfig(autoConnect, killSwitch);
    await App.SaveRoutingConfig(ruDirect, splitMode, cidrs, domains);
    await App.SaveAdvancedConfig(deadDropURLs, wlEnabled, wlMode, vkHashes, dionSlugs);

    (document.getElementById('settings-dialog') as HTMLDialogElement).close();
    statusLabel.textContent = (currentState === 'connected' || currentState === 'connecting')
        ? 'Сохранено (переподключитесь)'
        : 'Настройки сохранены';
});

refreshStatus();
