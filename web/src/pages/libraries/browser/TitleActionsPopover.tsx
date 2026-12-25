import { Button } from "@braedonsaunders/appkit-ui";
import { Ellipsis, RefreshCw } from "lucide-react";
import { useEffect, useId, useRef, type ReactNode, type RefObject } from "react";
import { createPortal } from "react-dom";
import { useAnchoredPanel } from "../../../components/AnchoredPanel";
import { t } from "../../../i18n";

export function TitleActionsPopover({
  open,
  onOpenChange,
  refreshing = false,
  triggerRef,
  children,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  refreshing?: boolean;
  triggerRef?: RefObject<HTMLButtonElement | null>;
  children: ReactNode;
}) {
  const ownTrigger = useRef<HTMLButtonElement>(null);
  const trigger = triggerRef ?? ownTrigger;
  const panel = useRef<HTMLDivElement>(null);
  const id = useId();
  const style = useAnchoredPanel(trigger, open, 192, 640, "end");
  const visible = open && !!style;

  useEffect(() => {
    if (visible) {
      panel.current
        ?.querySelector<HTMLButtonElement>("button:not([disabled])")
        ?.focus({ preventScroll: true });
    }
  }, [visible]);

  useEffect(() => {
    if (!open) return;
    const closeOutside = (event: PointerEvent) => {
      const target = event.target;
      if (!(target instanceof Element)) return;
      if (panel.current?.contains(target) || trigger.current?.contains(target)) return;
      if (target.closest("[data-ui-overlay]")) return;
      onOpenChange(false);
    };
    const closeOnEscape = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented) return;
      onOpenChange(false);
      trigger.current?.focus();
    };
    document.addEventListener("pointerdown", closeOutside);
    document.addEventListener("keydown", closeOnEscape);
    return () => {
      document.removeEventListener("pointerdown", closeOutside);
      document.removeEventListener("keydown", closeOnEscape);
    };
  }, [open, onOpenChange, trigger]);

  return (
    <>
      <Button
        ref={trigger}
        variant="ghost"
        size="sm"
        aria-expanded={open}
        aria-controls={open ? id : undefined}
        aria-haspopup="dialog"
        aria-busy={refreshing}
        aria-label={refreshing ? t("Refreshing metadata") : t("Metadata")}
        disabled={refreshing}
        onClick={() => onOpenChange(!open)}
      >
        {refreshing ? <RefreshCw size={16} className="animate-spin" /> : <Ellipsis size={16} />}
      </Button>
      {/* Remove the overlay as soon as it closes so Escape can reach the drawer. */}
      {open &&
        style &&
        createPortal(
          <div
            ref={panel}
            id={id}
            role="dialog"
            aria-label={t("Metadata")}
            data-ui-overlay
            style={style}
            className="catalog-title-actions z-[60] grid gap-0.5 rounded-md border border-border bg-elevated p-1 shadow-lg"
            onKeyDown={(event) => {
              if (event.key !== "Tab") return;
              const items = event.currentTarget.querySelectorAll<HTMLElement>(
                "button:not([disabled]), a[href]",
              );
              const first = items[0];
              const last = items[items.length - 1];
              event.stopPropagation();
              if (event.shiftKey && event.target === first) {
                event.preventDefault();
                last?.focus();
              } else if (!event.shiftKey && event.target === last) {
                event.preventDefault();
                first?.focus();
              }
            }}
          >
            {children}
          </div>,
          document.body,
        )}
    </>
  );
}
