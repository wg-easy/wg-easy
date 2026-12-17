import z from 'zod';

import { safeStringRefine, t } from '#shared/contracts/validation';
import { roles, type Role } from '#shared/utils/permissions';

const username = z
  .string({ message: t('validation.user.username') })
  .min(1, t('validation.user.username'));

const password = z
  .string({ message: t('validation.user.password') })
  .min(12, t('validation.user.password'))
  .pipe(safeStringRefine);

const remember = z.boolean({ message: t('validation.user.remember') });

const totpCode = z
  .string({ message: t('validation.user.totpCode') })
  // min and max to improve error messages
  .min(6, t('validation.user.totpCode'))
  .max(6, t('validation.user.totpCode'))
  .regex(/^\d{6}$/, t('validation.user.totpCode'))
  .pipe(safeStringRefine);

export const UserLoginSchema = z.object({
  username: username,
  password: password,
  remember: remember,
});

export const UserSetupSchema = z
  .object({
    username: username,
    password: password,
    confirmPassword: password,
  })
  .refine((val) => val.password === val.confirmPassword, {
    message: t('validation.user.passwordMatch'),
  });

const name = z
  .string({ message: t('validation.user.name') })
  .min(1, 'validation.user.name')
  .pipe(safeStringRefine);

const email = z
  .email({ message: t('validation.user.emailInvalid') })
  .min(5, t('validation.user.email'))
  .pipe(safeStringRefine)
  .nullable();

export const UserUpdateSchema = z.object({
  name: name,
  email: email,
});

export const UserUpdatePasswordSchema = z
  .object({
    currentPassword: password.nullable(),
    newPassword: password,
    confirmPassword: password,
  })
  .refine((val) => val.newPassword === val.confirmPassword, {
    message: t('validation.user.passwordMatch'),
  });

export const UserUpdateTotpSchema = z.union([
  z.object({
    type: z.literal('setup'),
  }),
  z.object({
    type: z.literal('create'),
    code: totpCode,
  }),
  z.object({
    type: z.literal('delete'),
    currentPassword: password,
  }),
]);

export const Verify2faSchema = z.object({
  totpCode: totpCode,
});

const role = z
  .number({ message: t('validation.user.role') })
  .refine((value) => value === roles.ADMIN || value === roles.CLIENT, {
    message: t('validation.user.role'),
  })
  .transform((value) => value as Role);

const userId = z.coerce
  .number({ message: t('validation.user.id') })
  .int(t('validation.user.id'))
  .positive(t('validation.user.id'));

export const AdminUserGetSchema = z.object({ id: userId });

export const AdminUserQuerySchema = z.object({
  filter: z.string().pipe(safeStringRefine).optional(),
  sortBy: z.enum(['name', 'username', 'role', 'createdAt']).optional(),
  sort: z.enum(['asc', 'desc']).optional(),
  page: z.coerce.number().int().min(1).default(1),
  pageSize: z.coerce.number().int().min(1).max(100).default(25),
});

export type AdminUserQueryType = z.infer<typeof AdminUserQuerySchema>;

export const AdminUserCreateSchema = z
  .object({
    username: username.pipe(safeStringRefine),
    name: name,
    email: email,
    role: role,
    // `null` creates a user that can only sign in through OAuth.
    password: password.nullable(),
  })
  .refine((val) => val.password !== null || val.email !== null, {
    message: t('validation.user.passwordOrEmail'),
  });

export type AdminUserCreateType = z.infer<typeof AdminUserCreateSchema>;

export const AdminUserUpdateSchema = z.object({
  name: name,
  email: email,
  role: role,
});

export type AdminUserUpdateType = z.infer<typeof AdminUserUpdateSchema>;

export const AdminUserEnabledSchema = z.object({
  enabled: z.boolean({ message: t('validation.enabled') }),
});

export const AdminUserPasswordSchema = z
  .object({
    newPassword: password,
    confirmPassword: password,
  })
  .refine((val) => val.newPassword === val.confirmPassword, {
    message: t('validation.user.passwordMatch'),
  });

export const AdminUserDeleteSchema = z
  .object({
    /** Only used when the delete policy is `reassign`. Defaults to the acting admin. */
    reassignTo: userId.optional(),
  })
  .optional();

export type AdminUserDeleteType = z.infer<typeof AdminUserDeleteSchema>;
