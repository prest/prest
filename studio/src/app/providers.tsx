import * as React from 'react'
import { QueryClientProvider, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { PrestClient } from '@/lib/api/client'
import { tokenStore, type TokenStore } from '@/lib/auth/token'
import {
	AuthContext,
	PrestClientContext,
	ThemeContext,
	createQueryClient,
	type AuthContextValue,
	type ResolvedTheme,
	type Theme,
	type ThemeContextValue,
} from './contexts'

/* -------------------------------------------------------------------------- */
/* Theme                                                                      */
/* -------------------------------------------------------------------------- */

const THEME_KEY = 'prest.studio.theme'

function readStoredTheme(): Theme {
	try {
		const v = globalThis.localStorage?.getItem(THEME_KEY)
		if (v === 'light' || v === 'dark' || v === 'system') return v
	} catch {
		/* ignore storage errors */
	}
	return 'system'
}

function systemPrefersDark(): boolean {
	return globalThis.matchMedia?.('(prefers-color-scheme: dark)').matches ?? false
}

export function ThemeProvider({ children }: { children: React.ReactNode }) {
	const [theme, setThemeState] = React.useState<Theme>(readStoredTheme)
	const [systemDark, setSystemDark] = React.useState<boolean>(systemPrefersDark)

	React.useEffect(() => {
		const mql = globalThis.matchMedia?.('(prefers-color-scheme: dark)')
		if (!mql) return
		const onChange = () => setSystemDark(mql.matches)
		mql.addEventListener('change', onChange)
		return () => mql.removeEventListener('change', onChange)
	}, [])

	const resolvedTheme: ResolvedTheme = theme === 'system' ? (systemDark ? 'dark' : 'light') : theme

	React.useEffect(() => {
		const root = document.documentElement
		root.classList.toggle('dark', resolvedTheme === 'dark')
		root.style.colorScheme = resolvedTheme
	}, [resolvedTheme])

	const setTheme = React.useCallback((next: Theme) => {
		setThemeState(next)
		try {
			globalThis.localStorage?.setItem(THEME_KEY, next)
		} catch {
			/* ignore storage errors */
		}
	}, [])

	const value = React.useMemo<ThemeContextValue>(
		() => ({ theme, resolvedTheme, setTheme }),
		[theme, resolvedTheme, setTheme],
	)

	return <ThemeContext value={value}>{children}</ThemeContext>
}

/* -------------------------------------------------------------------------- */
/* Auth                                                                       */
/* -------------------------------------------------------------------------- */

export function AuthProvider({
	store = tokenStore,
	children,
}: {
	store?: TokenStore
	children: React.ReactNode
}) {
	const queryClient = useQueryClient()
	const snapshot = React.useSyncExternalStore(store.subscribe, store.getSnapshot, store.getSnapshot)

	const setToken = React.useCallback(
		(token: string, remember?: boolean) => {
			store.set(token, remember)
			void queryClient.resetQueries()
		},
		[store, queryClient],
	)

	const clearToken = React.useCallback(() => {
		store.clear()
		void queryClient.resetQueries()
	}, [store, queryClient])

	const value = React.useMemo<AuthContextValue>(
		() => ({
			...snapshot,
			hasToken: snapshot.token !== null && snapshot.token.length > 0,
			setToken,
			clearToken,
		}),
		[snapshot, setToken, clearToken],
	)

	return <AuthContext value={value}>{children}</AuthContext>
}

/* -------------------------------------------------------------------------- */
/* pREST client                                                               */
/* -------------------------------------------------------------------------- */

export function PrestClientProvider({
	client,
	children,
}: {
	client?: PrestClient
	children: React.ReactNode
}) {
	// A single client instance reads the live token on every request, so it does
	// not need to be recreated when the token changes.
	const instance = React.useMemo(
		() => client ?? new PrestClient({ getToken: () => tokenStore.getToken() }),
		[client],
	)
	return <PrestClientContext value={instance}>{children}</PrestClientContext>
}

/* -------------------------------------------------------------------------- */
/* Root composition                                                           */
/* -------------------------------------------------------------------------- */

export function AppProviders({
	children,
	queryClient,
}: {
	children: React.ReactNode
	queryClient?: QueryClient
}) {
	const [client] = React.useState(() => queryClient ?? createQueryClient())
	return (
		<QueryClientProvider client={client}>
			<ThemeProvider>
				<AuthProvider>
					<PrestClientProvider>{children}</PrestClientProvider>
				</AuthProvider>
			</ThemeProvider>
		</QueryClientProvider>
	)
}
