import { useEffect, useRef, useState } from "react";
import { Check, Copy } from "lucide-react";
import { copyText, cx } from "../utils";

type CopyButtonProps = {
  value: string | (() => string);
  label?: string;
  copiedLabel?: string;
  showLabel?: boolean;
  className?: string;
  disabled?: boolean;
  variant?: "outline" | "quiet" | "solid";
};

export function CopyButton({
  value,
  label = "Copy",
  copiedLabel = "Copied",
  showLabel = false,
  className,
  disabled = false,
  variant = "outline",
}: CopyButtonProps) {
  const [copied, setCopied] = useState(false);
  const timer = useRef<number | undefined>(undefined);

  useEffect(() => {
    return () => {
      if (timer.current !== undefined) window.clearTimeout(timer.current);
    };
  }, []);

  async function handleCopy() {
    let text = "";
    try {
      text = typeof value === "function" ? value() : value;
    } catch {
      return;
    }
    const ok = await copyText(text);
    if (!ok) return;
    setCopied(true);
    if (timer.current !== undefined) window.clearTimeout(timer.current);
    timer.current = window.setTimeout(() => setCopied(false), 1700);
  }

  const accessibleLabel = copied ? copiedLabel : label;
  const icon = copied ? <Check aria-hidden="true" /> : <Copy aria-hidden="true" />;

  if (!showLabel) {
    return (
      <button
        type="button"
        className={cx(
          "icon-btn",
          variant === "outline" && "icon-btn--bordered",
          copied && "copy-btn--copied",
          className,
        )}
        onClick={handleCopy}
        aria-label={accessibleLabel}
        title={accessibleLabel}
        disabled={disabled}
      >
        {icon}
      </button>
    );
  }

  return (
    <button
      type="button"
      className={cx("btn btn--secondary btn--sm", copied && "copy-btn--copied", className)}
      onClick={handleCopy}
      disabled={disabled}
      aria-label={accessibleLabel}
    >
      {icon}
      <span aria-hidden="true">{accessibleLabel}</span>
    </button>
  );
}
