# MCP server

Read this when connecting an agent to Kapten over MCP instead of shell commands.

Kapten's MCP server is `https://mcp.kapten.io/mcp` (Streamable HTTP). It has a tool for each operation of the API, reads and writes. There is nothing to install, and it does not use the CLI's login: the agent opens a browser, where the user picks the organization and the access.

`kapten skills install --mcp` adds it to the configuration of the coding agents on this machine; `--agent` names one, `--global` installs for the user. For Claude Code without the CLI: `claude mcp add --transport http kapten https://mcp.kapten.io/mcp`.

## Sign in

- Only the user can approve the page. Ask them to check the name of the application and to choose the organization and the access.
- **Read only** is enough to list resources and read runs and logs. **Read and write** is needed to create, change, deploy or delete.
- The connection keeps one organization. To use another, or to change the access, disconnect the server in the client and connect it again.
- A call has 1 MiB at most, files included.

## CLI or MCP

Use the CLI when a shell is available: its help shows schemas, and `-o json` with `jq` composes well. Use MCP for clients without a shell, or to give an agent read-only access. In CI, use the CLI with an OAuth application's credentials: the MCP server needs a person to sign in.

Details: https://docs.kapten.io/guides/connect-an-ai-assistant.md

The docs have their own MCP server, for search only: `https://docs.kapten.io/mcp`.
