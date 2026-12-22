import { createContext, useContext, type ReactNode } from "react";

export type AuthContextValue = {
  token: string;
  authRequired: boolean;
  authEpoch: number;
  setToken: (token: string) => void;
  replaceToken: (token: string) => void;
  forgetToken: () => void;
};

const AuthContext = createContext<AuthContextValue | null>(null);

export function AuthProvider({
  value,
  children,
}: {
  value: AuthContextValue;
  children: ReactNode;
}) {
  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>;
}

export function useAuth(): AuthContextValue {
  const value = useContext(AuthContext);
  if (!value) throw new Error("useAuth must be used inside AuthProvider");
  return value;
}
