# el-mcp-server

[日本語](README.ja.md)

<!-- mcp-name: io.github.thekuwayama/el-mcp-server -->

[![Actions Status](https://github.com/thekuwayama/el-mcp-server/actions/workflows/ci.yaml/badge.svg)](https://github.com/thekuwayama/el-mcp-server/actions/workflows/ci.yaml)
[![ECHONET Lite MRA](https://img.shields.io/badge/ECHONET_Lite_MRA-v1.4.0-blue)](https://echonet.jp/spec_mra_rr3/)
[![license](https://img.shields.io/badge/license-MIT-brightgreen.svg)](LICENSE.txt)

An MCP (Model Context Protocol) server for ECHONET Lite specification data and devices on the LAN. Implemented in Go.

## MCP Tools

All tools are read-only (`ReadOnlyHint: true`) except `set_property` and `render_smartmeter_ui`, which write to devices. The tools fall into four groups, and event subscription is available in addition to them:

- **Specification search** — searches the embedded (`//go:embed`) MRA JSON and manufacturer code list in-process (no external communication)
- **Device communication** — queries ECHONET Lite devices on the LAN over UDP
- **Event subscription** — delivers property value notifications (INF) from devices to MCP Events-capable clients
- **Product search** — sends HTTP requests to echonet.jp
- **UI rendering** — shows device communication results as a dashboard in MCP Apps-capable clients

### Specification Search (Static Data)

Searches the embedded JSON data of the [MRA (Machine Readable Appendix)](https://echonet.jp/spec_mra_rr3/) — the official machine-readable version of the ECHONET Lite Appendix — and the [manufacturer code list](#data-sources).

| Tool | Description |
|---|---|
| `search_device_class` | Search device classes by name, keyword, or EOJ code |
| `list_epc` | List the EPCs (property codes) of a device class |
| `get_epc_detail` | Get the details of a specific EPC (data type, unit, access rules) |
| `search_manufacturer` | Search manufacturers by partial name match or manufacturer code |

Supported device classes (16 in total):

- Node profile (`0EF0XX`)
- Temperature sensor (`0011XX`)
- Humidity sensor (`0012XX`)
- CO2 sensor (`001BXX`)
- Home air conditioner (`0130XX`)
- Electric water heater (`026BXX`)
- Instantaneous water heater (`0272XX`)
- Household solar power generation (`0279XX`)
- Floor heater (`027BXX`)
- Fuel cell (`027CXX`)
- Storage battery (`027DXX`)
- EV charger and discharger (`027EXX`)
- Power distribution board metering (`0287XX`)
- Low-voltage smart electric energy meter (`0288XX`)
- General lighting (`0290XX`)
- EV Charger (`02A1XX`)

### ECHONET Lite Device Communication (UDP / LAN)

Communicates with ECHONET Lite devices on the same LAN over UDP (port 3610).

| Tool | Description |
|---|---|
| `discover_devices` | Discover devices on the LAN via multicast (224.0.23.0) |
| `get_property` | Read an EPC property value from a device with Get. For EPC `8A` (manufacturer code), a `manufacturer_name` field is added automatically. For EPC `9D` / `9E` / `9F` (property maps), an `epcs` field lists the EPCs |
| `set_property` | Write an EPC property value to a device with SetC (response required). **This changes the actual state of the device** (`ReadOnlyHint: false` / `DestructiveHint: true`) |

### Event Subscription (MCP Events)

Delivers the property value notifications (INF) that devices send on their own as [MCP Events](https://modelcontextprotocol.io/seps/3415-events-extension) (SEP-3415). Ask something like "Tell me when the operation mode of the storage battery changes", and the notification makes the AI act.

| Event | Description |
|---|---|
| `property.announced` | Fires for each property in an INF. Can be filtered by `ip` / `eoj` / `epc` / `edt` (all optional) |

- Devices only announce the EPCs in their status change announcement property map (EPC `9D`). For other EPCs, call `get_property` periodically to detect changes
- Poll is the only delivery mode. The client must support MCP protocol 2026-07-28 or later and MCP Events
- In Claude Code this is a beta feature: start it with the environment variable `CLAUDE_CODE_EXPERIMENTAL_MCP_EVENTS=1` ([documentation](https://code.claude.com/docs/en/mcp#mcp-events))
- UDP port 3610 stays bound during a subscription and is released about 2 seconds after it ends. During a subscription, other el-mcp-server processes on the same machine cannot communicate with devices. To use it from several sessions, share one process in [HTTP mode](#running)

### Product Search (HTTP)

| Tool | Description |
|---|---|
| `search_certified_products` | Search certified and registered products on [echonet.jp](https://echonet.jp/product/echonet-lite/) |

### UI Rendering (MCP Apps)

Fetches the state of a device and, in clients that support [MCP Apps](https://modelcontextprotocol.io/community/seps/1865-mcp-apps-interactive-user-interfaces-for-mcp) (SEP-1865), shows it as a `ui://el-mcp-server/<device>` dashboard.

| Tool | Description |
|---|---|
| `render_battery_ui` | Shows the operation status, operation mode, remaining stored electricity, and instantaneous charging/discharging electric energy of a storage battery (EOJ `027DXX`). The operation status and operation mode can be controlled |
| `render_solar_ui` | Shows the operation status, instantaneous amount of electricity generated, cumulative amount of electric energy generated/sold, system-interconnected type, and output power restraint status of household solar power generation (EOJ `0279XX`). Read-only |
| `render_v2h_ui` | Shows the operation status, operation mode, remaining stored electricity of the vehicle mounted battery, instantaneous charging/discharging electric energy, cumulative amount of charging/discharging electric energy, and vehicle connection status of an EV charger and discharger (V2H, EOJ `027EXX`). The operation status and operation mode can be controlled |
| `render_aircon_ui` | Shows the operation status, operation mode, set temperature, room temperature, and air flow rate of a home air conditioner (EOJ `0130XX`). The operation status, operation mode, set temperature, and air flow rate can be controlled |
| `render_smartmeter_ui` | Shows the operation status, instantaneous electric power, instantaneous currents, and cumulative amount of electric energy of a low-voltage smart electric energy meter (EOJ `0288XX`), along with a chart/table of the electric energy bought/sold every 30 minutes on the day given by `date` (JST, defaults to today). You can move to the previous/next day. Fetching the history rewrites the day for which the historical data of measured cumulative amounts of electric energy is to be retrieved (EPC `E5`) and restores the original value afterwards (`ReadOnlyHint: false` / `DestructiveHint: false`) |

In clients that do not support MCP Apps (such as the Claude Code CLI), the JSON is returned as is, just as with any other tool.

## Architecture

Each of the four tool groups obtains its data in a different way.

### Specification Search (Static Data)

The MRA JSON and the manufacturer code list are embedded into the binary at build time. Tool calls involve no external communication and complete in-process.

```mermaid
sequenceDiagram
    participant AI as AI (MCP client)
    participant S as el-mcp-server

    Note over AI,S: MCP protocol (stdio / HTTP)

    AI->>+S: tools/call search_device_class / list_epc / get_epc_detail / search_manufacturer
    Note over S: Search the embedded MRA JSON and manufacturer code list<br/>(no external communication)
    S-->>-AI: Device classes / EPC definitions / manufacturers
```

### ECHONET Lite Device Communication (UDP / LAN)

Every tool call queries devices on the same LAN over UDP in real time (on demand; no data is collected in advance).

```mermaid
sequenceDiagram
    participant AI as AI (MCP client)
    participant S as el-mcp-server
    participant D as ECHONET Lite device<br/>(same LAN)

    Note over AI,S: MCP protocol (stdio / HTTP)

    AI->>+S: tools/call discover_devices
    S->>+D: UDP multicast 224.0.23.0:3610<br/>Get self-node instance list S (EPC D6)
    D-->>-S: Get_Res (EOJ list of the objects it holds)
    S-->>-AI: Device IPs / EOJ list

    AI->>+S: tools/call get_property (ip, eoj, epc)
    S->>+D: UDP unicast <ip>:3610<br/>Get (specified EPC)
    D-->>-S: Get_Res (property value EDT)
    S-->>-AI: Property value (hex)

    AI->>+S: tools/call set_property (ip, eoj, epc, edt)
    S->>+D: UDP unicast <ip>:3610<br/>SetC (specified EPC, value to write EDT)
    D-->>-S: Set_Res (success) or SetC_SNA (failure)
    S-->>-AI: Write result
```

`discover_devices` / `get_property` / `set_property` can only reach devices on the LAN that the machine running el-mcp-server belongs to.

ECHONET Lite devices send their responses to UDP port 3610 regardless of the source port of the request, so el-mcp-server binds UDP port 3610 while it communicates, not only for `discover_devices` but also for `get_property` / `set_property` / `render_*_ui` (`SO_REUSEADDR` / `SO_REUSEPORT` are not set). Concurrent tool calls and event subscriptions share one socket, and each receives only the frames meant for it. Requests to the same device are sent one at a time.

If the EPC is not writable or the EDT is malformed, the device returns `SetC_SNA` and `set_property` reports it as an error.

### Event Subscription (MCP Events)

The MCP client manages the subscription. It calls `events/poll` periodically, and el-mcp-server returns the matching INFs received since the previous poll.

```mermaid
sequenceDiagram
    participant AI as AI (MCP client)
    participant S as el-mcp-server
    participant D as ECHONET Lite device<br/>(same LAN)

    Note over AI,S: MCP protocol (stdio / HTTP)

    AI->>+S: events/poll property.announced (ip, eoj, epc)
    S->>+D: UDP unicast <ip>:3610<br/>Get status change announcement property map (EPC 9D)
    D-->>-S: Get_Res (EPCs announced with INF)
    Note over S: Bind UDP port 3610 and start receiving INFs
    S-->>-AI: No events / cursor

    loop During the subscription
        AI->>+S: events/poll (cursor)
        S-->>-AI: No events / cursor
    end

    D-)S: UDP multicast 224.0.23.0:3610<br/>INF (changed property value EDT)
    AI->>+S: events/poll (cursor)
    S-->>-AI: property.announced (ip, eoj, epc, edt_hex) / cursor
    Note over AI: Act on the event as the user asked

    Note over AI,S: Unsubscribing just stops the events/poll calls<br/>(there is no RPC for it)
    Note over S: Release UDP port 3610 when the next poll does not come
```

### Product Search (HTTP)

On a tool call, the server sends an HTTP request to echonet.jp, parses the HTML response, and returns the result.

```mermaid
sequenceDiagram
    participant AI as AI (MCP client)
    participant S as el-mcp-server
    participant W as echonet.jp

    Note over AI,S: MCP protocol (stdio / HTTP)

    AI->>+S: tools/call search_certified_products
    S->>+W: HTTP GET /product/echonet-lite/<br/>(con_manufacturer / con_product_type / pro_num)
    W-->>-S: HTML response
    Note over S: Parse the HTML and extract the product list
    S-->>-AI: Product name, manufacturer, certification number, etc.
```

### UI Rendering (MCP Apps)

`render_*_ui` performs ECHONET Lite device communication (UDP) internally and returns the result as an ordinary `CallToolResult`. An MCP Apps-capable client fetches the HTML pointed to by `_meta.ui.resourceUri` in the tool definition and renders it as a dashboard. The HTML lives in `tools/ui/templates/` and is embedded at build time. The common script shared by all the HTML files is inlined into each of them at startup.

The JSON returned as `structuredContent` follows the same naming convention across all tools (snake_case, with the unit suffixes `_w` / `_a` / `_percent` / `_kwh`; temperatures have no unit suffix).

```mermaid
sequenceDiagram
    participant AI as AI (MCP Apps client)
    participant S as el-mcp-server
    participant D as Storage battery<br/>(same LAN, EOJ 027DXX)

    Note over AI,S: MCP protocol (stdio / HTTP)

    AI->>+S: tools/call render_battery_ui (ip, eoj)
    S->>+D: UDP unicast <ip>:3610<br/>Get (operation status, operation mode, remaining stored electricity, instantaneous charging/discharging electric energy)
    D-->>-S: Get_Res (property value EDT)
    S-->>-AI: CallToolResult (JSON)
    Note over AI: Fetch the HTML pointed to by _meta.ui.resourceUri in the tool definition<br/>with resources/read ui://el-mcp-server/battery and render the dashboard

    Note over AI: The user toggles the operation status or<br/>changes the operation mode on the dashboard
    AI->>+S: tools/call set_property (ip, eoj, epc, edt)
    S->>+D: UDP unicast <ip>:3610<br/>SetC (EPC 80: operation status or EPC DA: operation mode)
    D-->>-S: Set_Res (success) or SetC_SNA (failure)
    S-->>-AI: Write result
    AI->>+S: tools/call render_battery_ui (ip, eoj)
    Note over S,D: Fetch the latest state again
    S-->>-AI: CallToolResult (JSON)<br/>Re-render the dashboard with the latest state
```

The dashboard can send `tools/call` directly to the host through the MCP Apps postMessage bridge, so its controls update the screen by calling `set_property` → `render_*_ui` (re-fetch) without going through the AI. The previous/next day buttons on the smart meter dashboard call `render_smartmeter_ui` in the same way.

## Installation

Go 1.27.4 or later is required.

```bash
go install github.com/thekuwayama/el-mcp-server@latest
```

The binary is placed at `$(go env GOPATH)/bin/el-mcp-server`. To update, run the same command again.

### Claude Code

```bash
claude mcp add -s user el-mcp-server -- "$(go env GOPATH)/bin/el-mcp-server"
```

- `-s user` is the user scope, which makes the server available no matter which directory you start Claude Code in. If you omit it, the server is registered in the local scope, which is limited to the directory where you ran the command
- You can check the registration and connection status with `claude mcp get el-mcp-server`

### Claude Desktop

Download the `.mcpb` for your environment from [Releases](https://github.com/thekuwayama/el-mcp-server/releases), then drag and drop it onto Claude Desktop or select it from "Add extension".

| Environment | File |
|---|---|
| macOS (Apple Silicon) | `el-mcp-server_<version>_darwin_arm64.mcpb` |
| Windows (x64) | `el-mcp-server_<version>_windows_amd64.mcpb` |

- On Windows, device discovery and communication use UDP port 3610, so you need to allow the communication in Windows Defender Firewall on first launch. Note that testing on Windows has been limited
- `.mcpb` is the [MCP Bundle](https://github.com/anthropics/mcpb) format, so the same steps work for any other client that supports `.mcpb`

Once the server is registered, the tools are called when you ask Claude things like "Find the ECHONET Lite devices on my LAN", "List the EPCs of the smart meter", "Show the UI for the storage battery at 192.168.1.50", "Show the UI for the solar power system at 192.168.1.60", "Show the UI for the V2H at 192.168.1.70", or "Set the operation mode of the air conditioner at 192.168.1.100 to cooling".

### For Developers (Building from Source)

```bash
git clone git@github.com:thekuwayama/el-mcp-server.git

cd el-mcp-server

make build

go install .
```

#### Running

stdio mode (default)

```bash
el-mcp-server
```

HTTP mode (Streamable HTTP)

```bash
el-mcp-server -transport http
```

## Data Sources

- [ECHONET Lite Specification Ver.1.14](https://echonet.jp/spec_v114_lite/) — frame structure and UDP communication specification
- [MRA (Machine Readable Appendix) v1.4.0](https://echonet.jp/spec_mra_rr3/) — device class and EPC definitions. The official JSON version of Appendix Release R is stored in `echonet/spec/mra/` and embedded at build time
- [ECHONET Lite certified product search](https://echonet.jp/product/echonet-lite/) — fetched at runtime by `search_certified_products`
- [Manufacturer code list](https://echonet.jp/wp/wp-content/uploads/pdf/General/Echonet/ManufacturerCode/list_code.xlsx) — used by `search_manufacturer` and for resolving EPC `8A`. Stored in `echonet/spec/manufacturers/codes.json` and embedded at build time. It can be regenerated with `make manufacturers`, and CI (`generated.yaml`) opens an update PR monthly

The specifications can be found on the [specifications page on echonet.jp](https://echonet.jp/spec_g/).

## Updating the MRA Data

For how to replace the JSON in `echonet/spec/mra/` with the latest MRA (Machine Readable Appendix), see the Claude Code skill `/update-mra` ([`.claude/skills/update-mra/SKILL.md`](.claude/skills/update-mra/SKILL.md)). `cmd/update-mra` handles the VERSION comparison, download, extraction, and copy in one go.

## Limitations

- No authentication mechanism is implemented. The [MCP Authorization specification](https://modelcontextprotocol.io/specification/2025-06-18/basic/authorization), which is based on OAuth 2.1, states that implementations using an HTTP-based transport SHOULD conform to it when supporting authorization, but this server does not implement it. Use HTTP mode only within a trusted network. Cross-origin requests from web pages in a browser (detected via `Origin` / `Sec-Fetch-Site`) are rejected with 403
- Only SetC is supported for writing to devices. SetI, which requires no response, is not implemented because a successful write cannot be confirmed
- `set_property` changes the actual state of a device (operation mode, temperature setting, etc.). Before calling it, check with `get_epc_detail` that the target EPC is writable and that the EDT is in the correct format
- The `maker` / `category` / `keyword` parameters of `search_certified_products` are all applied as filters in the search form on echonet.jp. `maker` is a partial match against the Japanese name used on echonet.jp (e.g. `パナソニック`), so the English name (e.g. `Panasonic`) will not match. `category` takes a device category name as used on echonet.jp (e.g. `家庭用エアコン`). When it is given, the category list is fetched from the search page and the name is converted to the corresponding value. The maximum `limit` is 100
- `discover_devices` / `get_property` / `set_property` support IPv4 only (UDP4 sockets). IPv6 ECHONET Lite devices (multicast address `FF02::1`) cannot be discovered or controlled
