# olivetin-mcp

A small MCP server for [OliveTin-for-Channels](https://github.com/bnhf/OliveTin). It lets an AI app, such as Claude Desktop or Claude Code, use the Actions in OliveTin.

If an Action needs a password or other secret, or deletes something you can't get back, the AI can't run it. It gives you a link to OliveTin's own form instead, with the other values filled in. You check the form and press Start.

There are two ways to use it:

- **[Claude Desktop](#claude-desktop):** a file you install with one click. It runs on your own computer.
- **[Container](#container):** for AI apps that connect over your local network.

It needs OliveTin-for-Channels 2026.12.30 or later.

## Before you start

- **Action output is sent to the AI.** The healthcheck report, for example, includes server addresses, the client list and the hosts file. Anything that looks like a password or token is replaced with `[hidden]`, but that can't catch everything. Block an Action if it could print a secret.
- **Don't choose "always allow" for `run_action` in your AI app.** It can restart, change or delete things, so your app should ask you each time.
- **Giving an Action an `id` makes it available to the AI.** This includes Actions you add to OliveTin's `config.yaml` yourself. Without an `id`, an Action is never available.
- **Keep OliveTin and the container's port 1341 on your local network.** The connections aren't encrypted, and OliveTin itself has no password.

## Claude Desktop

The same file is for Windows and Mac, with Intel, AMD or ARM processors. The programs aren't signed, so Windows or macOS may warn about them.

1. Download `olivetin.mcpb` from the static file server in your OliveTin-for-Channels stack, or [from this repository](https://github.com/bnhf/OliveTin-MCP/raw/main/olivetin.mcpb).
2. Drag it onto the Settings page in Claude Desktop, and click **Install**.
3. Enter the address you use to open OliveTin in your browser, including the port, such as `http://192.168.1.10:1337`.

It needs no token and opens no port. The built-in kinds below always apply, because it doesn't use `mcp-actions.yaml`.

Other AI apps on the same computer can start the program themselves, with the argument `--stdio` and the environment variable `OLIVETIN_URL`.

## Container

```
AI app  --token-->  olivetin-mcp (port 1341)  -->  OliveTin (port 1337)
```

1. Make a token of at least 32 random characters, for example with `openssl rand -hex 32`.
2. Add this stack, with the token and your own addresses in its environment variables:

   ```yaml
   services:
     olivetin-mcp:
       image: bnhf/olivetin-mcp:test
       container_name: olivetin-mcp
       ports:
         - 1341:1341
       environment:
         - MCP_TOKEN=${MCP_TOKEN}
         - OLIVETIN_URL=${OLIVETIN_URL}
         - OLIVETIN_LINK_URL=${OLIVETIN_LINK_URL}
       volumes:
         - /data/olivetin-mcp:/config
       read_only: true
       cap_drop:
         - ALL
       security_opt:
         - no-new-privileges:true
       restart: unless-stopped
   ```

3. Connect your AI app to `http://<docker host>:1341/mcp`, with the header `Authorization: Bearer <token>`. In Claude Code:

   ```
   claude mcp add --transport http olivetin http://<docker host>:1341/mcp --header "Authorization: Bearer <token>"
   ```

| Variable | Default | Notes |
|---|---|---|
| `MCP_TOKEN` | none | Required, at least 32 characters |
| `OLIVETIN_URL` | none | Required. Where this container reaches OliveTin, such as `http://olivetin:1337` |
| `OLIVETIN_LINK_URL` | same as `OLIVETIN_URL` | Where your browser reaches OliveTin. Used only for links |
| `MCP_PORT` | `1341` | The port inside the container |

`/healthz` answers `ok` without a token.

## The four kinds of Action

| Kind | What the AI can do |
|---|---|
| `blocked` | Nothing. It can't see the Action |
| `form` | Give you a link to the filled-in form. Used for every Action with a secret field, and for those that delete something for good |
| `lookup` | Run it. It changes nothing on the DVR or its containers |
| `run` | Run it. It may change something, so your AI app should ask you first |

The debug log viewer is always blocked. New Actions with an `id` are `run`.

In the container, you can change the kind of an Action. Edit `mcp-actions.yaml` in the folder mounted at `/config`. The server creates this file at the first start, with instructions in it:

```yaml
actions:
  channels-dvr: blocked
  updateprerelease: form
```

Changes apply within 60 seconds. If the file has a mistake, the AI can't use anything until it's fixed, and the container's log says what's wrong.

## Tools

| Tool | What it does |
|---|---|
| `list_actions` | Lists the available Actions, and shows this program's version |
| `describe_action` | Shows an Action's fields |
| `look_up` | Runs a `lookup` Action |
| `run_action` | Runs a `run` or `lookup` Action |
| `get_result` | Gets the result of an Action that takes longer than 45 seconds |
| `open_form` | Returns a link to a filled-in form, and runs nothing |

Only one Action runs at a time. The container and each Claude Desktop keep track of this separately.

## Building

```
docker build -t olivetin-mcp:local .
docker run --rm -v "$PWD:/src" -w /src golang:1.27-alpine go test .
```

To build `olivetin.mcpb`:

```
docker build --target bundle -o . .
```

The built `olivetin.mcpb` is kept in this repository, and the OliveTin-for-Channels image downloads it from the `main` branch. After changing the program, set the new `version` in both `main.go` and `bundle/manifest.json`, as `YYYY.MM.DD.HHMM`, run the tests, and build and commit the bundle too.
