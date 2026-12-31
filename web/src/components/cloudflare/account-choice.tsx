import { useEffect, useId, useRef } from "react";

import { FieldMessage } from "@/components/form-field";
import { Label } from "@/components/ui/label";
import { RadioGroup, RadioGroupItem } from "@/components/ui/radio-group";
import type { CloudflareAccount } from "@/lib/cloudflare";
import { errorId } from "@/lib/field-errors";
import { focusFirstField } from "@/lib/focus";

// AccountChoice asks which of several accounts to connect. It takes the
// focus when it appears, and its reason does when a choice is refused.
export function AccountChoice({
  accounts,
  value,
  onChange,
  error,
  disabled,
}: {
  accounts: CloudflareAccount[];
  value: string;
  onChange: (id: string) => void;
  error: string;
  disabled: boolean;
}) {
  const id = useId();
  const group = useRef<HTMLDivElement>(null);
  useEffect(() => {
    focusFirstField(group.current);
  }, []);
  // The button that had the focus was disabled meanwhile.
  useEffect(() => {
    if (error) document.getElementById(errorId(id))?.focus();
  }, [error, id]);
  return (
    <div className="grid gap-2">
      <p id={id} className="text-sm font-medium">
        Which account?
      </p>
      <RadioGroup
        ref={group}
        aria-labelledby={id}
        aria-describedby={error ? errorId(id) : undefined}
        value={value}
        onValueChange={onChange}
        disabled={disabled}
      >
        {accounts.map((a) => (
          <div key={a.id} className="flex items-center gap-2">
            <RadioGroupItem id={`${id}-${a.id}`} value={a.id} />
            <Label htmlFor={`${id}-${a.id}`} className="flex min-h-10 flex-1 items-center font-normal [overflow-wrap:anywhere] sm:min-h-8">
              {a.name}
            </Label>
          </div>
        ))}
      </RadioGroup>
      <FieldMessage id={id} message={error} />
    </div>
  );
}
