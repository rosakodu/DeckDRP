import { ConfirmModal } from "@decky/ui";
import { FC } from "react";

interface DrdGuideModalProps {
  closeModal?: () => void;
}

export const DrdGuideModal: FC<DrdGuideModalProps> = ({ closeModal }) => {
  return (
    <ConfirmModal
      strTitle="Как включить USB-C (DRD) в BIOS"
      strOKButtonText="Понятно"
      bAlertDialog={true}
      onOK={closeModal}
      onCancel={closeModal}
    >
      <div style={{ display: "flex", flexDirection: "column", gap: "10px", fontSize: "13px", lineHeight: "1.4" }}>
        <div>1. Полностью выключите Steam Deck (Завершение работы).</div>
        <div>2. Зажмите кнопку <b>Громкость +</b> и нажмите кнопку <b>Питания</b>, чтобы войти в BIOS.</div>
        <div>3. Перейдите в <b>Setup Utility → Advanced → USB Configuration</b>.</div>
        <div>4. Измените <b>USB Dual Role Device</b> с <b>Host</b> на <b>DRD</b>.</div>
        <div>5. Нажмите <b>Exit → Exit Saving Changes</b>.</div>
        <div style={{ opacity: 0.75, marginTop: "4px" }}>
          Используйте USB-C кабель с поддержкой передачи данных. Для USB 3.x нужны совместимые кабель и порт ПК.
        </div>
      </div>
    </ConfirmModal>
  );
};
