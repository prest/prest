import * as React from 'react'
import { QueryClient } from '@tanstack/react-query'
import type { PrestClient } from '@/lib/api/client'
import type { TokenSnapshot } from '@/lib/auth/token'

// Contexts and hooks live apart from the components in providers.tsx, because
// React Fast Refresh only works in files that export nothing but components.

export type Theme = 'light' | 'dark' | 'system'
export type ResolvedTheme = 'light' | 'dark'

export interface ThemeContextValue {
	theme: Theme
	resolvedTheme: ResolvedTheme
	setTheme: (theme: Theme) => void
}

export const ThemeContext = React.createContext<ThemeContextValue | null>(null)

export function useTheme(): ThemeContextValue {
	const ctx = React.useContext(ThemeContext)
	if (!ctx) throw new Error('useTheme must be used within <ThemeProvider>')
	return ctx
}

export interface AuthContextValue extends TokenSnapshot {
	hasToken: boolean
	setToken: (token: string, remember?: boolean) => void
	clearToken: () => void
}

export const AuthContext = React.createContext<AuthContextValue | null>(null)

export function useAuth(): AuthContextValue {
	const ctx = React.useContext(AuthContext)
	if (!ctx) throw new Error('useAuth must be used within <AuthProvider>')
	return ctx
}

export const PrestClientContext = React.createContext<PrestClient | null>(null)

export function usePrestClient(): PrestClient {
	const ctx = React.useContext(PrestClientContext)
	if (!ctx) throw new Error('usePrestClient must be used within <PrestClientProvider>')
	return ctx
}

export function createQueryClient(): QueryClient {
	return new QueryClient({
		defaultOptions: {
			queries: {
				retry: false,
				refetchOnWindowFocus: false,
				staleTime: 30_000,
			},
		},
	})
}
