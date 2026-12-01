export const OIDC_AUTH_HEADER = "X-Gitslice-OIDC-Auth";

export interface OidcSessionPublic {
  subjectId: string;
  email?: string;
  name?: string;
  expiresAt: string;
}

export interface OidcTokenResponseBody {
  token: string;
  session: OidcSessionPublic;
}

export function isOidcSessionExpired(expiresAt: string | null | undefined, nowMs = Date.now()): boolean {
  if (!expiresAt) {
    return true;
  }
  const parsed = Date.parse(expiresAt);
  if (!Number.isFinite(parsed)) {
    return true;
  }
  return parsed <= nowMs;
}
