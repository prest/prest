# Studio build

Studio is built into `internal/studio/dist` and embedded in the Go binary with `go:embed`. Changing the source alone does **not** update the binary.

After any change under `studio/` (source, tests that affect the app build, dependencies, or build config such as `package.json`, `vite.config.*`, `pnpm-lock.yaml`, `pnpm-workspace.yaml`), and before calling the task done:

```sh
make studio-build
git status --short internal/studio/dist
```

- [ ] `make studio-build` succeeded. If it fails, the task is not finished; fix the build.
- [ ] Generated changes under `internal/studio/dist` are in the final diff. Do not discard or leave them out.

Lint, typecheck and unit tests (`make studio-check`) depend on the risk of the change. The rebuild does not.
