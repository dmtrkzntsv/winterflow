import { useEffect, useState } from "react";
import { useLocation, useNavigate, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";

import { AuthScreen } from "@/components/auth-screen";
import { LoginForm } from "@/components/login-form";
import { RecoverySignIn } from "@/components/recovery-sign-in";
import { ServerUnreachable } from "@/components/server-unreachable";
import { Spinner } from "@/components/ui/spinner";
import { isStandalone } from "@/config";
import { LoginError } from "@/context/auth-context-base";
import { useAuth } from "@/context/use-auth";
import { useAuthState } from "@/hooks/use-auth-state";
import { useInstance } from "@/lib/instance";
import { returnTarget, type ReturnFrom } from "@/lib/return-path";
import { signInErrorText } from "@/lib/sign-in";

type LoginState = { from?: ReturnFrom; email?: string } | undefined;

// LoginPage is /login. A fresh (unclaimed) instance has no account to log
// in to, so it goes to the setup screen (/register) instead; when the
// cloud's state can't be read the form stays (and offers no sign-up and no
// providers), and any other server is asked again first (useAuthState). A
// sign-in, with the password or a provider, goes on to ?next= (a
// same-origin path; the guard sets it), else home. A provider sign-in that
// failed comes back with ?error=<code>. A server connected to Winterflow
// cloud takes a recovery key and nothing else.
export default function LoginPage() {
  const { login, recover, isAuthenticated } = useAuth();
  const { connected } = useInstance();
  const navigate = useNavigate();
  const location = useLocation();
  const [search] = useSearchParams();
  const { t } = useTranslation();
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(() => {
    const code = search.get("error");
    return code ? signInErrorText(code) : null;
  });
  const { state: server, failed, unreachable } = useAuthState();
  // The standalone bundle runs on connected servers too: until the server
  // said which this is, neither form is shown.
  const asking = isStandalone && server === null && !failed;
  const state = location.state as LoginState;
  const redirectTo = returnTarget(search, state?.from);

  // /register sends a connected server back here.
  const fresh = server !== null && !server.recovery && server.bootstrap;
  useEffect(() => {
    if (fresh) navigate("/register", { replace: true });
  }, [fresh, navigate]);

  useEffect(() => {
    if (isAuthenticated) navigate(redirectTo, { replace: true });
  }, [isAuthenticated, navigate, redirectTo]);

  const handleSubmit = async (values: { email: string; password: string }) => {
    setIsSubmitting(true);
    setError(null);
    try {
      await login(values);
      navigate(redirectTo, { replace: true });
    } catch (err) {
      console.error("login failed", err);
      const refused = err instanceof LoginError && [400, 401].includes(err.status);
      setError(t(refused ? "login.errorCredentials" : "login.errorGeneric"));
    } finally {
      setIsSubmitting(false);
    }
  };

  if (connected) {
    return (
      <AuthScreen>
        <RecoverySignIn
          onSubmit={async (key) => {
            await recover?.(key);
            navigate(redirectTo, { replace: true });
          }}
        />
      </AuthScreen>
    );
  }
  if (unreachable) {
    return (
      <AuthScreen>
        <ServerUnreachable className="min-h-64" />
      </AuthScreen>
    );
  }
  if (asking || fresh) {
    return (
      <AuthScreen>
        <div className="flex min-h-64 items-center justify-center">
          <Spinner />
        </div>
      </AuthScreen>
    );
  }

  return (
    <AuthScreen>
      <LoginForm
        onSubmitCredentials={handleSubmit}
        isSubmitting={isSubmitting}
        error={error}
        providers={server?.providers ?? []}
        returnTo={redirectTo}
        registerEnabled={server?.registrationEnabled ?? false}
        defaultEmail={state?.email ?? ""}
      />
    </AuthScreen>
  );
}
