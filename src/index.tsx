import {
  ButtonItem,
  PanelSection,
  PanelSectionRow,
  ToggleField,
  showModal,
  staticClasses,
} from "@decky/ui";
import { callable, definePlugin } from "@decky/api";
import { FC, useEffect, useRef, useState } from "react";
import { FaUsb } from "react-icons/fa";
import { DrdGuideModal } from "./DrdGuideModal";
import { DeckDrdSettings, DeckDrdStatus } from "./types";

const getStatus = callable<[], DeckDrdStatus>("get_status");
const toggleServer = callable<[boolean], DeckDrdStatus>("toggle_server");
const saveSettings = callable<[Partial<DeckDrdSettings>], DeckDrdStatus>("save_settings");
const regeneratePin = callable<[], DeckDrdStatus>("regenerate_pin");

const Content: FC = () => {
  const [status, setStatus] = useState<DeckDrdStatus | null>(null);
  const [busy, setBusy] = useState(false);
  const [rpcError, setRpcError] = useState("");
  const [pollError, setPollError] = useState("");
  const operation = useRef(0);
  const actionRunning = useRef(false);
  const polling = useRef(false);

  useEffect(() => {
    let mounted = true;
    const refresh = async () => {
      if (actionRunning.current || polling.current) return;
      const sequence = operation.current;
      polling.current = true;
      try {
        const data = await getStatus();
        if (mounted && sequence === operation.current) {
          setStatus(data);
          setPollError("");
        }
      } catch {
        if (mounted && sequence === operation.current) {
          setPollError("Decky не вернул состояние DeckDRD");
        }
      } finally {
        polling.current = false;
      }
    };
    void refresh();
    const timer = setInterval(refresh, 3000);
    return () => {
      mounted = false;
      clearInterval(timer);
    };
  }, []);

  const runAction = async (action: () => Promise<DeckDrdStatus>) => {
    if (actionRunning.current) return;
    operation.current++;
    actionRunning.current = true;
    setBusy(true);
    setRpcError("");
    setPollError("");
    try {
      setStatus(await action());
    } catch (error) {
      setRpcError(error instanceof Error ? error.message : "Не удалось выполнить команду DeckDRD");
    } finally {
      actionRunning.current = false;
      setBusy(false);
    }
  };

  const handleToggle = (value: boolean) => runAction(() => toggleServer(value));
  const updateSetting = (patch: Partial<DeckDrdSettings>) => runAction(() => saveSettings(patch));
  const handleRegenPin = () => runAction(regeneratePin);

  if (!status) {
    return (
      <PanelSection title="DeckDRD">
        <PanelSectionRow>
          <div style={{ fontSize: "13px", opacity: 0.7 }}>{pollError || "Загрузка состояния…"}</div>
        </PanelSectionRow>
      </PanelSection>
    );
  }

  const { network, settings, running, last_error, sd_cards, internal_disk } = status;
  const usbColor = network.usb_connected
    ? "#4caf50"
    : network.drd_enabled
      ? "#ff9800"
      : "#f44336";

  const usbLabel = network.usb_connected
    ? `USB-C подключён (${network.usb_ip || "ожидание IPv4"})`
    : network.drd_enabled
      ? "DRD активен — подключите кабель к ПК"
      : "DRD выключен в BIOS";

  const phaseLabels: Record<DeckDrdStatus["phase"], string> = {
    stopped: "Отключён",
    waiting_for_network: "Ожидание сети",
    starting: "Запускается…",
    running: "Активен",
    error: "Ошибка",
  };
  const message = rpcError || pollError || last_error;

  return (
    <>
      <PanelSection title="Состояние и доступ">
        <PanelSectionRow>
          <div style={{ display: "flex", alignItems: "center", gap: "8px", padding: "4px 0" }}>
            <span
              style={{
                width: "10px",
                height: "10px",
                borderRadius: "50%",
                backgroundColor: usbColor,
                display: "inline-block",
                flexShrink: 0,
              }}
            />
            <span style={{ fontSize: "13px", fontWeight: 500 }}>{usbLabel}</span>
          </div>
        </PanelSectionRow>

        {network.usb_connected && network.usb_dhcp_active && (
          <PanelSectionRow>
            <div style={{ fontSize: "12px" }}>На ПК оставьте автоматическое получение IP для USB Ethernet.</div>
          </PanelSectionRow>
        )}
        {!network.drd_enabled && (
          <PanelSectionRow>
            <ButtonItem layout="below" onClick={() => showModal(<DrdGuideModal />)}>
              Как включить Type-C (DRD)
            </ButtonItem>
          </PanelSectionRow>
        )}

        <PanelSectionRow>
          <ToggleField
            label="Сетевой диск (SMB)"
            description={phaseLabels[status.phase]}
            checked={running || settings.enabled}
            disabled={busy}
            onChange={handleToggle}
          />
        </PanelSectionRow>

        {message && (
          <PanelSectionRow>
            <div style={{ color: "#f44336", fontSize: "12px" }}>{message}</div>
          </PanelSectionRow>
        )}

        {running && (
          <PanelSectionRow>
            <div
              style={{
                background: "rgba(255,255,255,0.06)",
                borderRadius: "6px",
                padding: "8px 10px",
                fontSize: "12px",
                display: "flex",
                flexDirection: "column",
                gap: "4px",
              }}
            >
              {status.endpoints.map(({ ip, port }) => (
                <div key={ip}>
                  <div>Windows: <b>{port === 445 ? `\\\\${ip}` : `${ip} (порт ${port})`}</b></div>
                  <div>Linux / macOS: <b>smb://{ip}{port === 445 ? "" : `:${port}`}</b></div>
                </div>
              ))}
              <div>Общие папки: {status.shares.join(", ")}</div>
              {!settings.guest_mode ? (
                <div>
                  Логин: <b>{settings.username}</b> | PIN: <b>{settings.pin}</b>
                </div>
              ) : (
                <div>Режим: Гостевой (без пароля)</div>
              )}
            </div>
          </PanelSectionRow>
        )}
      </PanelSection>

      <PanelSection title="Общие папки">
        <PanelSectionRow>
          <ToggleField
            label="Весь дек"
            description={`/home/deck (свободно ${internal_disk.free_gb} из ${internal_disk.total_gb} ГБ)`}
            checked={settings.share_home}
            disabled={busy}
            onChange={(v) => updateSetting({ share_home: v })}
          />
        </PanelSectionRow>
        <PanelSectionRow>
          <ToggleField
            label="SD-карта"
            description={
              sd_cards.length > 0
                ? `${sd_cards[0].label} (${sd_cards[0].free_gb} ГБ свободно)`
                : "Карта не обнаружена"
            }
            checked={settings.share_sd}
            disabled={busy}
            onChange={(v) => updateSetting({ share_sd: v })}
          />
        </PanelSectionRow>
      </PanelSection>

      <PanelSection title="Параметры">
        <PanelSectionRow>
          <ToggleField
            label="Настраивать USB-сеть"
            description="Использовать собственный USB Ethernet, если система его не предоставила"
            checked={settings.manage_usb}
            disabled={busy}
            onChange={(value) => updateSetting({ manage_usb: value })}
          />
        </PanelSectionRow>
        {settings.manage_usb && (
          <PanelSectionRow>
            <ToggleField
              label="USB-профиль RNDIS для Windows"
              description="В выключенном положении используется ECM"
              checked={settings.usb_profile === "rndis"}
              disabled={busy}
              onChange={(value) => updateSetting({ usb_profile: value ? "rndis" : "ecm" })}
            />
          </PanelSectionRow>
        )}
        <PanelSectionRow>
          <ToggleField
            label="Автозапуск по USB-C"
            description="Включать диск при подключении кабеля"
            checked={settings.auto_start_usb}
            disabled={busy}
            onChange={(v) => updateSetting({ auto_start_usb: v })}
          />
        </PanelSectionRow>
        <PanelSectionRow>
          <ToggleField
            label="Доступ также по Wi-Fi"
            description={network.wifi_ip ? `IP: ${network.wifi_ip}` : "Wi-Fi не подключён"}
            checked={settings.allow_wifi}
            disabled={busy}
            onChange={(v) => updateSetting({ allow_wifi: v })}
          />
        </PanelSectionRow>
        <PanelSectionRow>
          <ToggleField
            label="Гостевой вход (без PIN)"
            description="На Windows 11 может требовать PIN"
            checked={settings.guest_mode}
            disabled={busy}
            onChange={(v) => updateSetting({ guest_mode: v })}
          />
        </PanelSectionRow>
        {!settings.guest_mode && (
          <PanelSectionRow>
            <ButtonItem
              layout="below"
              description="Если ПК сохранит старый PIN, отключите папку и войдите снова."
              disabled={busy}
              onClick={handleRegenPin}
            >
              Обновить PIN ({settings.pin})
            </ButtonItem>
          </PanelSectionRow>
        )}
      </PanelSection>
    </>
  );
};

export default definePlugin(() => ({
  name: "DeckDRD",
  titleView: <div className={staticClasses.Title}>DeckDRD</div>,
  content: <Content />,
  icon: <FaUsb />,
}));
