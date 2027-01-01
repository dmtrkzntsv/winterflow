import { useState, type ReactNode } from "react";

import {
  AlertDialog,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";

export type ConfirmDialogProps = {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: ReactNode;
  description?: ReactNode;
  // confirmLabel names the action ("Remove", "Delete app"), never "OK".
  confirmLabel: string;
  pendingLabel?: string;
  cancelLabel?: string;
  // pendingCancelLabel lets the person close the dialog while a long action
  // runs (it carries on and reports its own end); Cancel then reads this
  // ("Close"). Without it the dialog can't be dismissed while pending.
  pendingCancelLabel?: string;
  // destructive (the default) paints the action red.
  destructive?: boolean;
  // onConfirm runs the action. The dialog shows it pending, closes when it
  // resolves and stays open (to retry or cancel) when it rejects; the
  // action reports its own failure (a toast).
  onConfirm: () => void | Promise<void>;
  // children is extra body (choices such as "Also delete the volumes").
  children?: ReactNode;
  // onCloseAutoFocus is where focus goes once the dialog closes (default:
  // back to what opened it — pass one when that leaves with its row).
  onCloseAutoFocus?: (event: Event) => void;
};

// ConfirmDialog is the one destructive-confirm of the app.
export function ConfirmDialog({
  open,
  onOpenChange,
  title,
  description,
  confirmLabel,
  pendingLabel,
  cancelLabel = "Cancel",
  pendingCancelLabel,
  destructive = true,
  onConfirm,
  children,
  onCloseAutoFocus,
}: ConfirmDialogProps) {
  const [pending, setPending] = useState(false);
  const dismissible = !pending || pendingCancelLabel !== undefined;

  const confirm = async () => {
    setPending(true);
    try {
      await onConfirm();
      onOpenChange(false);
    } catch {
      // onConfirm reported the failure; keep the dialog for a retry.
    } finally {
      setPending(false);
    }
  };

  return (
    <AlertDialog
      open={open}
      onOpenChange={(next) => {
        if (dismissible) onOpenChange(next);
      }}
    >
      <AlertDialogContent onCloseAutoFocus={onCloseAutoFocus} {...(description ? {} : { "aria-describedby": undefined })}>
        <AlertDialogHeader>
          <AlertDialogTitle>{title}</AlertDialogTitle>
          {description ? <AlertDialogDescription>{description}</AlertDialogDescription> : null}
        </AlertDialogHeader>
        {children}
        <AlertDialogFooter>
          <AlertDialogCancel disabled={!dismissible}>{pending ? (pendingCancelLabel ?? cancelLabel) : cancelLabel}</AlertDialogCancel>
          <Button variant={destructive ? "destructive" : "default"} disabled={pending} onClick={() => void confirm()}>
            {/* The spinner is decoration: the label already says it is pending. */}
            {pending ? <Spinner className="size-4" aria-hidden /> : null}
            {pending ? (pendingLabel ?? confirmLabel) : confirmLabel}
          </Button>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
