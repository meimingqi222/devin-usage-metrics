# Codex account switching

Codex account switching is opt-in. A successful switch restores the saved login to the credential store the local Codex client is configured to read, then reads that store back before activating the selected account in this app.

- `CODEX_HOME/auth.json` is the API-key or file-backed login. Its nested `tokens` OAuth shape is preserved.
- `CODEX_HOME/config.toml` tells Codex where to store auth (`cli_auth_credentials_store`) and which login flow to use (`forced_login_method`). A switch preserves that storage choice and changes only a conflicting existing root `forced_login_method` value, without reconstructing the file or changing unrelated configuration. An unsupported custom value is refused instead of silently reporting success.
- Absent explicit file/keyring settings retain the existing Auto behavior and OS-backed store handling. The effective credential document is read back after writing; an unavailable or empty entry does not count as success.
- A config write or verification failure is surfaced. The switch attempts to restore prior persistence state and does not advance the selected account.

The app uses the same `CODEX_HOME` as its current process. With the user's explicit confirmation, the existing desktop switch flow closes/reopens the Codex app or restarts its background service as necessary. Other running Codex CLI/IDE processes must be restarted by the user; the UI says so. Remote IDE sessions, SSH sessions, environments with a different `CODEX_HOME`, and clients running under another OS user do not use this machine's local auth or environment. Log in or switch in that environment separately.

This behavior follows the auth-store selection and login-mode concepts in `cockpit-tools`; the repository's saved-account, device identity, synchronization protocol, account model, and confirmation flow remain unchanged.
