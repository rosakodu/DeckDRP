export interface NetworkStatus {
  drd_enabled: boolean;
  udc_controllers: string[];
  usb_present: boolean;
  usb_connected: boolean;
  usb_ip: string;
  usb_dhcp_active: boolean;
  wifi_ip: string;
  hostname: string;
}

export interface SdCardInfo {
  name: string;
  label: string;
  path: string;
  free_gb: number;
  total_gb: number;
}

export interface DiskUsage {
  total_gb: number;
  free_gb: number;
}

export interface DeckDrdSettings {
  enabled: boolean;
  auto_start_usb: boolean;
  guest_mode: boolean;
  username: string;
  pin: string;
  port: number;
  allow_wifi: boolean;
  share_home: boolean;
  share_sd: boolean;
  manage_usb: boolean;
  usb_profile: "ecm" | "rndis";
}

export interface DeckDrdStatus {
  running: boolean;
  phase: "stopped" | "waiting_for_network" | "starting" | "running" | "error";
  endpoints: { ip: string; port: number; interface: string }[];
  shares: string[];
  active_listen: string;
  last_error: string;
  network: NetworkStatus;
  sd_cards: SdCardInfo[];
  internal_disk: DiskUsage;
  settings: DeckDrdSettings;
}
