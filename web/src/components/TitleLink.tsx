import type { ReactNode } from "react";

/** A title's name or poster that opens the title's drawer. It never opens the row it sits in. */
export function TitleLink({
  onOpen,
  label,
  className,
  children,
}: {
  onOpen?: () => void;
  /** Names a link without text, such as a poster. */
  label?: string;
  className?: string;
  children: ReactNode;
}) {
  if (!onOpen) return className ? <span className={className}>{children}</span> : <>{children}</>;
  return (
    <button
      type="button"
      data-title-link
      aria-label={label}
      aria-haspopup="dialog"
      className={`${className ?? ""} cursor-pointer text-left focus-visible:outline-none ${
        label
          ? "shrink-0 rounded-md transition-opacity hover:opacity-80 focus-visible:ring-2 focus-visible:ring-ring/50"
          : "hover:underline focus-visible:underline"
      }`}
      onClick={(e) => {
        e.stopPropagation();
        // Safari leaves a clicked button unfocused; the drawer gives focus back to it.
        e.currentTarget.focus({ preventScroll: true });
        onOpen();
      }}
    >
      {children}
    </button>
  );
}
