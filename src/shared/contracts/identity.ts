export type BrandedRole = { readonly __role: unique symbol };
export type Role = number & BrandedRole;
export type Actor = { id: number; role: Role };
export type OAuthProvider = 'google' | 'github' | 'oidc';

export type PublicUser = Actor & {
  username: string;
  name: string;
  email: string | null;
  totpVerified: boolean;
  oauthProvider: OAuthProvider | null;
  hasPassword: boolean;
};

export type PendingLogin = {
  type: 'password' | 'oauth';
  userId: number;
  remember: boolean;
  /** Session version observed when the first factor was accepted. */
  sessionVersion: number;
  /** Milliseconds since the Unix epoch. */
  expires_at: number;
};

/** User as shown to administrators. Never contains secrets. */
export type AdminUser = {
  id: number;
  /** Numeric role id, see `roles` in `#shared/utils/permissions`. */
  role: number;
  username: string;
  name: string;
  email: string | null;
  enabled: boolean;
  totpVerified: boolean;
  oauthProvider: OAuthProvider | null;
  hasPassword: boolean;
  clientCount: number;
  createdAt: string;
  updatedAt: string;
};

export type AdminUserPage = {
  users: AdminUser[];
  total: number;
  page: number;
  pageSize: number;
};
