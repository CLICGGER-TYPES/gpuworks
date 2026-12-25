import { QRCode } from "antd";

/**
 * The QR code of an otpauth:// address. The console has no QR component of its
 * own yet, so this is the one place that uses antd's.
 */
export default function OTPAuthQRCode({ value, label }: { value: string; label: string }) {
  return (
    <div role="img" aria-label={label} className="flex justify-center">
      <QRCode value={value} type="svg" size={168} bordered={false} />
    </div>
  );
}
