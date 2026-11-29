package tools

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/thekuwayama/el-mcp-server/echonet"
	"github.com/thekuwayama/el-mcp-server/tools/ui"
)

//go:embed ui/templates/common.js
var dashboardCommonJS string

//go:embed ui/templates/battery.html
var batteryDashboardTemplate string

//go:embed ui/templates/solar.html
var solarDashboardTemplate string

//go:embed ui/templates/v2h.html
var v2hDashboardTemplate string

//go:embed ui/templates/aircon.html
var airconDashboardTemplate string

//go:embed ui/templates/smartmeter.html
var smartmeterDashboardTemplate string

// Each dashboard gets the shared script inlined and, where it has <select>
// controls, the option tables the decoders use, so the templates don't carry
// their own copies.
var (
	batteryDashboardHTML = injectEnumTables(mustInjectCommonJS("battery.html", batteryDashboardTemplate), map[string][]ui.EnumOption{
		"OPERATION_MODES": ui.OperationModeOptions(),
	})
	solarDashboardHTML = mustInjectCommonJS("solar.html", solarDashboardTemplate)
	v2hDashboardHTML   = injectEnumTables(mustInjectCommonJS("v2h.html", v2hDashboardTemplate), map[string][]ui.EnumOption{
		"OPERATION_MODES": ui.V2HOperationModeOptions(),
	})
	airconDashboardHTML = injectEnumTables(mustInjectCommonJS("aircon.html", airconDashboardTemplate), map[string][]ui.EnumOption{
		"OPERATION_MODES": ui.AirconOperationModeOptions(),
		"FAN_LEVELS":      ui.AirFlowLevelOptions(),
	})
	smartmeterDashboardHTML = mustInjectCommonJS("smartmeter.html", smartmeterDashboardTemplate)
)

// commonJSPlaceholder marks where each dashboard template receives the shared
// script in ui/templates/common.js.
const commonJSPlaceholder = "<!-- el-mcp-server:common-js -->"

// injectCommonJS replaces the single commonJSPlaceholder in tmpl with an
// inline <script> holding js. ui:// resources must be served as one
// self-contained HTML document, so the script cannot be referenced externally.
func injectCommonJS(tmpl, js string) (string, error) {
	if n := strings.Count(tmpl, commonJSPlaceholder); n != 1 {
		return "", fmt.Errorf("template must contain %q exactly once, found %d", commonJSPlaceholder, n)
	}
	// "</script" inside the script would end the element early.
	if strings.Contains(strings.ToLower(js), "</script") {
		return "", fmt.Errorf("common script must not contain \"</script\"")
	}
	return strings.Replace(tmpl, commonJSPlaceholder, "<script>\n"+js+"</script>", 1), nil
}

// mustInjectCommonJS is injectCommonJS for the embedded templates, which are
// fixed at build time, so a failure is a programming error.
func mustInjectCommonJS(name, tmpl string) string {
	html, err := injectCommonJS(tmpl, dashboardCommonJS)
	if err != nil {
		panic(fmt.Sprintf("dashboard template %s: %v", name, err))
	}
	return html
}

// enumPlaceholder is the JS expression a template writes where a table is
// injected. It is a valid (empty) array literal so the raw template still
// parses.
func enumPlaceholder(name string) string {
	return "/*@enum:" + name + "*/[]"
}

// injectEnumTables replaces each enumPlaceholder(name) in html with the JSON
// encoding of tables[name]. It panics when a placeholder is missing: the
// templates are embedded at build time, so that is a programming error that
// the tests catch.
func injectEnumTables(html string, tables map[string][]ui.EnumOption) string {
	for name, opts := range tables {
		placeholder := enumPlaceholder(name)
		if !strings.Contains(html, placeholder) {
			panic(fmt.Sprintf("dashboard template has no %s placeholder", placeholder))
		}
		b, err := json.Marshal(opts)
		if err != nil {
			panic(err)
		}
		html = strings.ReplaceAll(html, placeholder, string(b))
	}
	return html
}

const batteryDashboardURI = "ui://el-mcp-server/battery"
const solarDashboardURI = "ui://el-mcp-server/solar"
const v2hDashboardURI = "ui://el-mcp-server/v2h"
const airconDashboardURI = "ui://el-mcp-server/aircon"
const smartmeterDashboardURI = "ui://el-mcp-server/smartmeter"

// MCPAppsUIMimeType is the MIME type required by the MCP Apps extension
// (SEP-1865) for ui:// resources.
const MCPAppsUIMimeType = "text/html;profile=mcp-app"

// dashboardResourceHandler returns an mcp.AddResource handler that serves the
// given pre-rendered dashboard HTML for any ui:// resource read request.
func dashboardResourceHandler(html string) func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{
					URI:      req.Params.URI,
					MIMEType: MCPAppsUIMimeType,
					Text:     html,
				},
			},
		}, nil
	}
}

// parseAndGuardEOJ parses eojHex and verifies it belongs to (groupCode,
// classCode), returning a ready-to-return error CallToolResult when either
// check fails. deviceDesc is embedded verbatim in the class-mismatch
// message, e.g. "蓄電池(EOJ 027Dxx)".
func parseAndGuardEOJ(eojHex, toolName, deviceDesc string, groupCode, classCode byte) (uint32, *mcp.CallToolResult) {
	eoj, errRes := parseEOJParam(eojHex)
	if errRes != nil {
		return 0, errRes
	}
	if byte(eoj>>16) != groupCode || byte(eoj>>8) != classCode {
		return 0, errorResult(fmt.Sprintf("%s は%s専用です。指定されたEOJ %s は対象外です。他の機器は get_property をご利用ください。", toolName, deviceDesc, eojHex))
	}
	return eoj, nil
}

// getProperties reads all of epcs from the device with a single Get, so an
// offline device costs one timeout rather than one per EPC. It returns nil
// (an empty lookup) when the request fails as a whole; EPCs the device
// couldn't read (Get_SNA with PDC = 0) are simply absent from the map.
func getProperties(ctx context.Context, ip string, eoj uint32, timeout time.Duration, epcs ...byte) map[byte][]byte {
	props, err := echonet.GetProperties(ctx, ip, eoj, timeout, epcs...)
	if err != nil {
		return nil
	}
	return props
}

// getString decodes epc from props with decode, returning "" if the property
// was not returned by the device or could not be decoded.
func getString(props map[byte][]byte, epc byte, decode func([]byte) (string, bool)) string {
	edt, ok := props[epc]
	if !ok {
		return ""
	}
	v, ok := decode(edt)
	if !ok {
		return ""
	}
	return v
}

// getEnum decodes a 1-byte state-enum epc from props and returns its label
// along with its raw EDT as a two-digit hex code, or two empty strings if
// the property was not returned by the device or could not be decoded. The
// code lets the dashboards select the matching option without
// reverse-looking-up the label.
func getEnum(props map[byte][]byte, epc byte, decode func([]byte) (string, bool)) (label, code string) {
	edt, ok := props[epc]
	if !ok {
		return "", ""
	}
	return decodeEnum(edt, decode)
}

// decodeEnum is getEnum's decoding step, split out so it can be tested
// without a device.
func decodeEnum(edt []byte, decode func([]byte) (string, bool)) (label, code string) {
	label, ok := decode(edt)
	if !ok {
		return "", ""
	}
	code, ok = ui.EnumCode(edt)
	if !ok {
		return "", ""
	}
	return label, code
}

// getPtr decodes epc from props with decode, returning nil if the property
// was not returned by the device or could not be decoded. Used for numeric
// fields, where a zero value would be indistinguishable from "not reported
// by the device".
func getPtr[T any](props map[byte][]byte, epc byte, decode func([]byte) (T, bool)) *T {
	edt, ok := props[epc]
	if !ok {
		return nil
	}
	v, ok := decode(edt)
	if !ok {
		return nil
	}
	return &v
}

// uiTool describes one render_*_ui tool together with the ui:// dashboard
// resource it renders into.
type uiTool struct {
	uri           string
	resourceName  string
	resourceTitle string
	html          string
	name          string
	description   string
	annotations   *mcp.ToolAnnotations
	// add registers the tool with its typed handler. Handlers differ in their
	// input type, so each entry wraps its handler with uiToolHandler.
	add func(*mcp.Server, *mcp.Tool)
}

// uiToolHandler returns a uiTool.add func that registers t with handler h,
// letting tools with different input types share one table.
func uiToolHandler[In any](h mcp.ToolHandlerFor[In, any]) func(*mcp.Server, *mcp.Tool) {
	return func(s *mcp.Server, t *mcp.Tool) {
		mcp.AddTool(s, t, h)
	}
}

// readOnlyUIToolAnnotations is used by render_*_ui tools that only Get
// properties. Operations on the dashboards go through set_property.
func readOnlyUIToolAnnotations() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true}
}

func uiTools() []uiTool {
	nonDestructive := false
	return []uiTool{
		{
			uri:           batteryDashboardURI,
			resourceName:  "battery_dashboard",
			resourceTitle: "蓄電池ダッシュボード",
			html:          batteryDashboardHTML,
			name:          "render_battery_ui",
			description:   "指定した蓄電池(EOJ 027Dxx)の現在状態(稼働状態・運転モード・蓄電残量・充放電電力)を取得し、MCP Apps対応クライアントではダッシュボードUIとして表示します。ダッシュボード上では稼働状態(ON/OFF)の切り替えと運転モードの変更が可能で、操作は内部でset_propertyツールを呼び出します。",
			annotations:   readOnlyUIToolAnnotations(),
			add:           uiToolHandler(renderBatteryUI),
		},
		{
			uri:           solarDashboardURI,
			resourceName:  "solar_dashboard",
			resourceTitle: "太陽光発電ダッシュボード",
			html:          solarDashboardHTML,
			name:          "render_solar_ui",
			description:   "指定した太陽光発電システム(EOJ 0279xx)の現在状態(稼働状態・瞬時発電電力・積算発電電力量・積算売電電力量・系統連系状態・出力抑制状態)を取得し、MCP Apps対応クライアントではダッシュボードUIとして表示します。このダッシュボードは読み取り専用です。",
			annotations:   readOnlyUIToolAnnotations(),
			add:           uiToolHandler(renderSolarUI),
		},
		{
			uri:           v2hDashboardURI,
			resourceName:  "v2h_dashboard",
			resourceTitle: "V2Hダッシュボード",
			html:          v2hDashboardHTML,
			name:          "render_v2h_ui",
			description:   "指定したV2H(電気自動車充放電器、EOJ 027Exx)の現在状態(稼働状態・運転モード・車載電池残容量・充放電電力・積算充電/放電電力量・車両接続状態)を取得し、MCP Apps対応クライアントではダッシュボードUIとして表示します。ダッシュボード上では稼働状態(ON/OFF)の切り替えと運転モードの変更が可能で、操作は内部でset_propertyツールを呼び出します。",
			annotations:   readOnlyUIToolAnnotations(),
			add:           uiToolHandler(renderV2HUI),
		},
		{
			uri:           airconDashboardURI,
			resourceName:  "aircon_dashboard",
			resourceTitle: "エアコンダッシュボード",
			html:          airconDashboardHTML,
			name:          "render_aircon_ui",
			description:   "指定した家庭用エアコン(EOJ 0130xx)の現在状態(稼働状態・運転モード・設定温度・室内温度・風量設定)を取得し、MCP Apps対応クライアントではダッシュボードUIとして表示します。ダッシュボード上では稼働状態(ON/OFF)の切り替え・運転モードの変更・設定温度の増減・風量の変更が可能で、操作は内部でset_propertyツールを呼び出します。",
			annotations:   readOnlyUIToolAnnotations(),
			add:           uiToolHandler(renderAirconUI),
		},
		{
			uri:           smartmeterDashboardURI,
			resourceName:  "smartmeter_dashboard",
			resourceTitle: "スマートメーターダッシュボード",
			html:          smartmeterDashboardHTML,
			name:          "render_smartmeter_ui",
			description:   "指定した低圧スマート電力量メータ(EOJ 0288xx)の現在状態(稼働状態・瞬時電力・瞬時電流(R相/T相)・積算電力量(正方向))と、指定日(dateで指定、省略時は今日)の30分毎の買電/売電電力量の履歴を取得し、MCP Apps対応クライアントではダッシュボードUIとして表示します。履歴は棒グラフで表示され、ダッシュボード上の前日/翌日ボタンで表示日を切り替えられます(内部でrender_smartmeter_uiを再度呼び出します)。履歴の読み出しには積算履歴収集日(EPC E5)への書き込みが必要ですが、取得後に元の値へ戻します。このダッシュボードは操作系のコントロールを持ちません。",
			// Not read-only: reading the history requires a SetC to EPC E5, so
			// clients must not run this tool without confirmation. The original
			// E5 value is restored afterwards, hence non-destructive.
			annotations: &mcp.ToolAnnotations{
				ReadOnlyHint:    false,
				DestructiveHint: &nonDestructive,
			},
			add: uiToolHandler(renderSmartmeterUI),
		},
	}
}

// AppTool is the MCP Apps UI metadata a render_*_ui tool declares: the
// ui:// resource it renders into and the MIME type that resource is served as.
type AppTool struct {
	ToolName         string `json:"toolName"`
	ResourceURI      string `json:"resourceUri"`
	ResourceMIMEType string `json:"resourceMimeType"`
}

// AppTools returns the MCP Apps UI metadata of the render_*_ui tools, sorted
// by tool name. It reads the registration table directly, without going
// through the MCP protocol, so it can serve as the expected value for what a
// client observes over the wire.
func AppTools() []AppTool {
	var ts []AppTool
	for _, t := range uiTools() {
		ts = append(ts, AppTool{
			ToolName:         t.name,
			ResourceURI:      t.uri,
			ResourceMIMEType: MCPAppsUIMimeType,
		})
	}
	slices.SortFunc(ts, func(a, b AppTool) int { return strings.Compare(a.ToolName, b.ToolName) })
	return ts
}

func registerUITools(s *mcp.Server) {
	for _, t := range uiTools() {
		s.AddResource(&mcp.Resource{
			URI:      t.uri,
			Name:     t.resourceName,
			Title:    t.resourceTitle,
			MIMEType: MCPAppsUIMimeType,
		}, dashboardResourceHandler(t.html))

		t.add(s, &mcp.Tool{
			Name:        t.name,
			Description: t.description,
			Annotations: t.annotations,
			Meta: mcp.Meta{
				"ui": map[string]any{
					"resourceUri": t.uri,
				},
			},
		})
	}
}

type renderBatteryUIParams struct {
	IP  string `json:"ip"  jsonschema:"蓄電池のIPアドレス。例: 192.168.1.50"`
	EOJ string `json:"eoj" jsonschema:"対象オブジェクトのEOJコード(4〜6桁16進、蓄電池クラス027Dのみ対応)。例: 027D01"`
}

type batteryUIState struct {
	IP                       string `json:"ip"`
	EOJ                      string `json:"eoj"`
	OperatingStatus          string `json:"operating_status,omitempty"`
	OperationMode            string `json:"operation_mode,omitempty"`
	OperationModeCode        string `json:"operation_mode_code,omitempty"` // raw EPC 0xDA EDT, e.g. "42"
	RemainingCapacityPercent *int   `json:"remaining_capacity_percent,omitempty"`
	ChargeDischargePowerW    *int32 `json:"charge_discharge_power_w,omitempty"`
}

func renderBatteryUI(ctx context.Context, _ *mcp.CallToolRequest, params *renderBatteryUIParams) (*mcp.CallToolResult, any, error) {
	eoj, errRes := parseAndGuardEOJ(params.EOJ, "render_battery_ui", "蓄電池(EOJ 027Dxx)", 0x02, 0x7D)
	if errRes != nil {
		return errRes, nil, nil
	}

	const timeout = 5 * time.Second

	props := getProperties(ctx, params.IP, eoj, timeout,
		ui.OperatingStatusEPC, ui.OperationModeEPC, ui.RemainingCapacityPercentEPC, ui.ChargeDischargePowerEPC)

	operationMode, operationModeCode := getEnum(props, ui.OperationModeEPC, ui.DecodeOperationMode)
	state := batteryUIState{
		IP:                       params.IP,
		EOJ:                      formatEOJ(eoj),
		OperatingStatus:          getString(props, ui.OperatingStatusEPC, ui.DecodeOperatingStatus),
		OperationMode:            operationMode,
		OperationModeCode:        operationModeCode,
		RemainingCapacityPercent: getPtr(props, ui.RemainingCapacityPercentEPC, ui.DecodePercent),
		ChargeDischargePowerW:    getPtr(props, ui.ChargeDischargePowerEPC, ui.DecodeSignedPowerW),
	}

	if state.OperatingStatus == "" && state.OperationMode == "" && state.RemainingCapacityPercent == nil && state.ChargeDischargePowerW == nil {
		return errorResult(fmt.Sprintf("蓄電池(IP: %s, EOJ: %s)から表示可能なプロパティを取得できませんでした。", params.IP, state.EOJ)), nil, nil
	}

	return jsonResult(state)
}

type renderSolarUIParams struct {
	IP  string `json:"ip"  jsonschema:"太陽光発電システムのIPアドレス。例: 192.168.1.50"`
	EOJ string `json:"eoj" jsonschema:"対象オブジェクトのEOJコード(4〜6桁16進、住宅用太陽光発電クラス0279のみ対応)。例: 027901"`
}

type solarUIState struct {
	IP                          string   `json:"ip"`
	EOJ                         string   `json:"eoj"`
	OperatingStatus             string   `json:"operating_status,omitempty"`
	InstantaneousPowerW         *uint16  `json:"instantaneous_power_w,omitempty"`
	CumulativeGeneratedKWh      *float64 `json:"cumulative_generated_kwh,omitempty"`
	CumulativeSoldKWh           *float64 `json:"cumulative_sold_kwh,omitempty"`
	SelfConsumptionPercent      *int     `json:"self_consumption_percent,omitempty"`
	SystemInterconnectionStatus string   `json:"system_interconnection_status,omitempty"`
	OutputPowerRestraintStatus  string   `json:"output_power_restraint_status,omitempty"`
}

func renderSolarUI(ctx context.Context, _ *mcp.CallToolRequest, params *renderSolarUIParams) (*mcp.CallToolResult, any, error) {
	eoj, errRes := parseAndGuardEOJ(params.EOJ, "render_solar_ui", "住宅用太陽光発電(EOJ 0279xx)", 0x02, 0x79)
	if errRes != nil {
		return errRes, nil, nil
	}

	const timeout = 5 * time.Second

	props := getProperties(ctx, params.IP, eoj, timeout,
		ui.OperatingStatusEPC, ui.InstantaneousElectricPowerGenerationEPC, ui.CumulativeElectricEnergyOfGenerationEPC,
		ui.CumulativeElectricEnergySoldEPC, ui.SystemInterconnectionStatusEPC, ui.OutputPowerRestraintStatusEPC)

	state := solarUIState{
		IP:                          params.IP,
		EOJ:                         formatEOJ(eoj),
		OperatingStatus:             getString(props, ui.OperatingStatusEPC, ui.DecodeOperatingStatus),
		InstantaneousPowerW:         getPtr(props, ui.InstantaneousElectricPowerGenerationEPC, ui.DecodeUnsignedPowerW),
		CumulativeGeneratedKWh:      getPtr(props, ui.CumulativeElectricEnergyOfGenerationEPC, ui.DecodeCumulativeEnergyKWh),
		CumulativeSoldKWh:           getPtr(props, ui.CumulativeElectricEnergySoldEPC, ui.DecodeCumulativeEnergyKWh),
		SystemInterconnectionStatus: getString(props, ui.SystemInterconnectionStatusEPC, ui.DecodeSystemInterconnectionStatus),
		OutputPowerRestraintStatus:  getString(props, ui.OutputPowerRestraintStatusEPC, ui.DecodeOutputPowerRestraintStatus),
	}
	if state.CumulativeGeneratedKWh != nil && state.CumulativeSoldKWh != nil {
		if v, ok := ui.SelfConsumptionPercent(*state.CumulativeGeneratedKWh, *state.CumulativeSoldKWh); ok {
			state.SelfConsumptionPercent = &v
		}
	}

	if state.OperatingStatus == "" && state.InstantaneousPowerW == nil && state.CumulativeGeneratedKWh == nil &&
		state.CumulativeSoldKWh == nil && state.SystemInterconnectionStatus == "" && state.OutputPowerRestraintStatus == "" {
		return errorResult(fmt.Sprintf("太陽光発電システム(IP: %s, EOJ: %s)から表示可能なプロパティを取得できませんでした。", params.IP, state.EOJ)), nil, nil
	}

	return jsonResult(state)
}

type renderV2HUIParams struct {
	IP  string `json:"ip"  jsonschema:"V2H(電気自動車充放電器)のIPアドレス。例: 192.168.1.50"`
	EOJ string `json:"eoj" jsonschema:"対象オブジェクトのEOJコード(4〜6桁16進、電気自動車充放電器クラス027Eのみ対応)。例: 027E01"`
}

type v2hUIState struct {
	IP                       string   `json:"ip"`
	EOJ                      string   `json:"eoj"`
	OperatingStatus          string   `json:"operating_status,omitempty"`
	OperationMode            string   `json:"operation_mode,omitempty"`
	OperationModeCode        string   `json:"operation_mode_code,omitempty"` // raw EPC 0xDA EDT, e.g. "42"
	RemainingCapacityPercent *int     `json:"remaining_capacity_percent,omitempty"`
	ChargeDischargePowerW    *int32   `json:"charge_discharge_power_w,omitempty"`
	CumulativeChargingKWh    *float64 `json:"cumulative_charging_kwh,omitempty"`
	CumulativeDischargingKWh *float64 `json:"cumulative_discharging_kwh,omitempty"`
	VehicleConnectionStatus  string   `json:"vehicle_connection_status,omitempty"`
}

func renderV2HUI(ctx context.Context, _ *mcp.CallToolRequest, params *renderV2HUIParams) (*mcp.CallToolResult, any, error) {
	eoj, errRes := parseAndGuardEOJ(params.EOJ, "render_v2h_ui", "V2H(電気自動車充放電器、EOJ 027Exx)", 0x02, 0x7E)
	if errRes != nil {
		return errRes, nil, nil
	}

	const timeout = 5 * time.Second

	props := getProperties(ctx, params.IP, eoj, timeout,
		ui.OperatingStatusEPC, ui.OperationModeEPC, ui.RemainingCapacityPercentEPC, ui.ChargeDischargePowerEPC,
		ui.CumulativeChargingEnergyEPC, ui.CumulativeDischargingEnergyEPC, ui.VehicleConnectionStatusEPC)

	operationMode, operationModeCode := getEnum(props, ui.OperationModeEPC, ui.DecodeV2HOperationMode)
	state := v2hUIState{
		IP:                       params.IP,
		EOJ:                      formatEOJ(eoj),
		OperatingStatus:          getString(props, ui.OperatingStatusEPC, ui.DecodeOperatingStatus),
		OperationMode:            operationMode,
		OperationModeCode:        operationModeCode,
		RemainingCapacityPercent: getPtr(props, ui.RemainingCapacityPercentEPC, ui.DecodePercent),
		ChargeDischargePowerW:    getPtr(props, ui.ChargeDischargePowerEPC, ui.DecodeSignedPowerW),
		CumulativeChargingKWh:    getPtr(props, ui.CumulativeChargingEnergyEPC, ui.DecodeCumulativeEnergyKWh),
		CumulativeDischargingKWh: getPtr(props, ui.CumulativeDischargingEnergyEPC, ui.DecodeCumulativeEnergyKWh),
		VehicleConnectionStatus:  getString(props, ui.VehicleConnectionStatusEPC, ui.DecodeVehicleConnectionStatus),
	}

	if state.OperatingStatus == "" && state.OperationMode == "" && state.RemainingCapacityPercent == nil &&
		state.ChargeDischargePowerW == nil && state.CumulativeChargingKWh == nil &&
		state.CumulativeDischargingKWh == nil && state.VehicleConnectionStatus == "" {
		return errorResult(fmt.Sprintf("V2H(IP: %s, EOJ: %s)から表示可能なプロパティを取得できませんでした。", params.IP, state.EOJ)), nil, nil
	}

	return jsonResult(state)
}

type renderAirconUIParams struct {
	IP  string `json:"ip"  jsonschema:"家庭用エアコンのIPアドレス。例: 192.168.1.50"`
	EOJ string `json:"eoj" jsonschema:"対象オブジェクトのEOJコード(4〜6桁16進、家庭用エアコンクラス0130のみ対応)。例: 013001"`
}

type airconUIState struct {
	IP                string `json:"ip"`
	EOJ               string `json:"eoj"`
	OperatingStatus   string `json:"operating_status,omitempty"`
	OperationMode     string `json:"operation_mode,omitempty"`
	OperationModeCode string `json:"operation_mode_code,omitempty"` // raw EPC 0xB0 EDT, e.g. "42"
	TargetTemperature *int   `json:"target_temperature,omitempty"`
	RoomTemperature   *int   `json:"room_temperature,omitempty"`
	AirFlowLevel      string `json:"air_flow_level,omitempty"`
	AirFlowLevelCode  string `json:"air_flow_level_code,omitempty"` // raw EPC 0xA0 EDT, e.g. "41"
}

func renderAirconUI(ctx context.Context, _ *mcp.CallToolRequest, params *renderAirconUIParams) (*mcp.CallToolResult, any, error) {
	eoj, errRes := parseAndGuardEOJ(params.EOJ, "render_aircon_ui", "家庭用エアコン(EOJ 0130xx)", 0x01, 0x30)
	if errRes != nil {
		return errRes, nil, nil
	}

	const timeout = 5 * time.Second

	props := getProperties(ctx, params.IP, eoj, timeout,
		ui.OperatingStatusEPC, ui.AirconOperationModeEPC, ui.TargetTemperatureEPC, ui.RoomTemperatureEPC, ui.AirFlowLevelEPC)

	operatingStatus := getString(props, ui.OperatingStatusEPC, ui.DecodeOperatingStatus)
	operationMode, operationModeCode := getEnum(props, ui.AirconOperationModeEPC, ui.DecodeAirconOperationMode)
	targetTemperature := getPtr(props, ui.TargetTemperatureEPC, ui.DecodeTargetTemperature)
	roomTemperature := getPtr(props, ui.RoomTemperatureEPC, ui.DecodeRoomTemperature)
	airFlowLevel, airFlowLevelCode := getEnum(props, ui.AirFlowLevelEPC, ui.DecodeAirFlowLevel)
	state := airconUIState{
		IP:                params.IP,
		EOJ:               formatEOJ(eoj),
		OperatingStatus:   operatingStatus,
		OperationMode:     operationMode,
		OperationModeCode: operationModeCode,
		TargetTemperature: targetTemperature,
		RoomTemperature:   roomTemperature,
		AirFlowLevel:      airFlowLevel,
		AirFlowLevelCode:  airFlowLevelCode,
	}

	if state.OperatingStatus == "" && state.OperationMode == "" && state.TargetTemperature == nil &&
		state.RoomTemperature == nil && state.AirFlowLevel == "" {
		return errorResult(fmt.Sprintf("エアコン(IP: %s, EOJ: %s)から表示可能なプロパティを取得できませんでした。", params.IP, state.EOJ)), nil, nil
	}

	return jsonResult(state)
}

// smartmeterHistoryDateLayout is the format of render_smartmeter_ui's date
// parameter and of the date it reports back.
const smartmeterHistoryDateLayout = "2006-01-02"

// jst is the time zone the meter divides days in: EPC 0xE5 selects the log by
// days ago in JST, so "today" must be taken in JST even when the server runs
// in another zone (e.g. a UTC container). Japan has no DST, so a fixed zone is
// exact and, unlike time.LoadLocation, needs no tzdata on the host.
var jst = time.FixedZone("JST", 9*60*60)

type renderSmartmeterUIParams struct {
	IP   string `json:"ip"  jsonschema:"低圧スマート電力量メータのIPアドレス。例: 192.168.1.50"`
	EOJ  string `json:"eoj" jsonschema:"対象オブジェクトのEOJコード(4〜6桁16進、低圧スマート電力量メータクラス0288のみ対応)。例: 028801"`
	Date string `json:"date,omitempty" jsonschema:"30分毎の電力量履歴を表示する日付(YYYY-MM-DD)。省略時は今日。今日から99日前まで指定可能。日付はJST(日本時間)基準。例: 2026-11-14"`
	// HistoryOnly is set by the dashboard's previous/next-day buttons, which
	// only need the history; skipping the current-state properties keeps
	// four EPCs out of the Get on every day change.
	HistoryOnly bool `json:"history_only,omitempty" jsonschema:"trueの場合は履歴(EPC E2/E4)とその換算に必要なEPC D3/E1のみ取得し、稼働状態・瞬時電力・瞬時電流・積算電力量は取得しない。ダッシュボードの前日/翌日ボタンが使用する。省略時はfalse"`
}

type smartmeterUIState struct {
	IP                   string   `json:"ip"`
	EOJ                  string   `json:"eoj"`
	OperatingStatus      string   `json:"operating_status,omitempty"`
	InstantaneousPowerW  *int32   `json:"instantaneous_power_w,omitempty"`
	InstantaneousRPhaseA *float64 `json:"instantaneous_r_phase_a,omitempty"`
	InstantaneousTPhaseA *float64 `json:"instantaneous_t_phase_a,omitempty"`
	CumulativeEnergyKWh  *float64 `json:"cumulative_energy_kwh,omitempty"`
	// History always names the requested day; its slots are omitted when the
	// log could not be read, with HistoryError explaining why (e.g. the meter
	// returned the log of a different day than requested).
	History      smartmeterHistoryDay `json:"history"`
	HistoryError string               `json:"history_error,omitempty"`
}

// smartmeterHistoryDay is one day of half-hourly energy. Slots is nil when
// the day's log could not be read.
type smartmeterHistoryDay struct {
	Date           string                  `json:"date"`
	DaysAgo        int                     `json:"days_ago"`
	Slots          []smartmeterHistorySlot `json:"slots,omitempty"`
	TotalImportKWh *float64                `json:"total_import_kwh,omitempty"`
	TotalExportKWh *float64                `json:"total_export_kwh,omitempty"`
}

// smartmeterHistorySlot is the energy bought (import, EPC 0xE2) and sold
// (export, EPC 0xE4) in the half hour starting at Time. A nil value means the
// meter has no data for that slot.
type smartmeterHistorySlot struct {
	Time      string   `json:"time"`
	ImportKWh *float64 `json:"import_kwh,omitempty"`
	ExportKWh *float64 `json:"export_kwh,omitempty"`
}

// parseHistoryDate resolves render_smartmeter_ui's date parameter against now
// (local time) into the number of days ago EPC 0xE5 expects. An empty date
// means today. Dates in the future or beyond what EPC 0xE5 can select are
// rejected.
func parseHistoryDate(date string, now time.Time) (int, error) {
	if date == "" {
		return 0, nil
	}
	target, err := time.ParseInLocation(smartmeterHistoryDateLayout, date, now.Location())
	if err != nil {
		return 0, fmt.Errorf("date の形式が正しくありません(YYYY-MM-DDで指定してください): %s", date)
	}
	// Count calendar days via UTC midnights so a DST shift can't skew the
	// division.
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	ty, tm, td := target.Date()
	daysAgo := int(today.Sub(time.Date(ty, tm, td, 0, 0, 0, 0, time.UTC)).Hours() / 24)
	switch {
	case daysAgo < 0:
		return 0, fmt.Errorf("未来の日付は指定できません: %s", date)
	case daysAgo > ui.MaxEnergyLogDay:
		return 0, fmt.Errorf("date は今日から%d日前までの日付を指定してください: %s", ui.MaxEnergyLogDay, date)
	}
	return daysAgo, nil
}

func renderSmartmeterUI(ctx context.Context, _ *mcp.CallToolRequest, params *renderSmartmeterUIParams) (*mcp.CallToolResult, any, error) {
	eoj, errRes := parseAndGuardEOJ(params.EOJ, "render_smartmeter_ui", "低圧スマート電力量メータ(EOJ 0288xx)", 0x02, 0x88)
	if errRes != nil {
		return errRes, nil, nil
	}

	now := time.Now().In(jst)
	daysAgo, err := parseHistoryDate(params.Date, now)
	if err != nil {
		return errorResult(err.Error()), nil, nil
	}

	const timeout = 5 * time.Second

	state := smartmeterUIState{
		IP:  params.IP,
		EOJ: formatEOJ(eoj),
		History: smartmeterHistoryDay{
			Date:    now.AddDate(0, 0, -daysAgo).Format(smartmeterHistoryDateLayout),
			DaysAgo: daysAgo,
		},
	}

	// The coefficient (0xD3) and unit (0xE1) scale both the current cumulative
	// reading and the history, so they are always read; the current-state
	// properties are added unless only the history is wanted. All of them go
	// in a single Get.
	epcs := []byte{ui.CumulativeElectricEnergyUnitEPC, ui.CoefficientEPC}
	if !params.HistoryOnly {
		epcs = append(epcs, ui.OperatingStatusEPC, ui.InstantaneousElectricPowerEPC,
			ui.InstantaneousCurrentsEPC, ui.CumulativeElectricEnergyEPC)
	}
	props := getProperties(ctx, params.IP, eoj, timeout, epcs...)

	if !params.HistoryOnly {
		state.OperatingStatus = getString(props, ui.OperatingStatusEPC, ui.DecodeOperatingStatus)
		state.InstantaneousPowerW = getPtr(props, ui.InstantaneousElectricPowerEPC, ui.DecodeInstantaneousPowerW)
		if currents := getPtr(props, ui.InstantaneousCurrentsEPC, ui.DecodeInstantaneousCurrents); currents != nil {
			state.InstantaneousRPhaseA = currents.RPhaseA
			state.InstantaneousTPhaseA = currents.TPhaseA
		}
	}

	unitFactor := getPtr(props, ui.CumulativeElectricEnergyUnitEPC, ui.DecodeEnergyUnit)
	if unitFactor != nil {
		coefficient := getPtr(props, ui.CoefficientEPC, ui.DecodeCoefficient)
		if !params.HistoryOnly {
			if rawEnergy := getPtr(props, ui.CumulativeElectricEnergyEPC, ui.DecodeRawCumulativeEnergy); rawEnergy != nil {
				kwh := ui.CumulativeEnergyKWh(*rawEnergy, coefficient, *unitFactor)
				state.CumulativeEnergyKWh = &kwh
			}
		}
		if err := fetchSmartmeterHistory(ctx, params.IP, eoj, &state.History, coefficient, *unitFactor, timeout); err != nil {
			state.HistoryError = err.Error()
		}
	} else {
		state.HistoryError = "積算電力量単位(EPC E1)を取得できないため、履歴を電力量に換算できませんでした。"
	}

	// In history_only mode the caller (the dashboard) already shows the current
	// state, so a missing history is reported via history_error rather than as
	// a failed call, letting the dashboard move to the new day and show why.
	if !params.HistoryOnly && state.OperatingStatus == "" && state.InstantaneousPowerW == nil && state.InstantaneousRPhaseA == nil &&
		state.CumulativeEnergyKWh == nil && state.History.Slots == nil {
		return errorResult(fmt.Sprintf("低圧スマート電力量メータ(IP: %s, EOJ: %s)から表示可能なプロパティを取得できませんでした。", params.IP, state.EOJ)), nil, nil
	}

	return jsonResult(state)
}

// smartmeterHistoryMu serializes fetchSmartmeterHistory. Its
// get-original/set/read/restore sequence on EPC 0xE5 must not interleave with
// another call: otherwise a second call may take the first call's temporary
// value as the "original" and restore it last, leaving 0xE5 changed. udpMu only
// serializes individual requests, so it does not cover the whole sequence. One
// lock for all meters is enough: udpMu already lets only one request through
// at a time, and there is normally a single meter.
var smartmeterHistoryMu sync.Mutex

// fetchSmartmeterHistory fills day's slots and totals from the half-hourly
// energy log of the day day.DaysAgo days ago. For each log it selects the collection day with a SetC on EPC
// 0xE5 and then reads EPC 0xE2 (import) and 0xE4 (export). The day after is
// read too, only for its 00:00 reading, which closes the 23:30-24:00 slot.
// The collection day is meter-wide state another controller (e.g. a HEMS) may
// rely on, so the original value is written back when done. Calls are
// serialized (see smartmeterHistoryMu).
func fetchSmartmeterHistory(ctx context.Context, ip string, eoj uint32, day *smartmeterHistoryDay, coefficient *uint32, unitFactor float64, timeout time.Duration) error {
	smartmeterHistoryMu.Lock()
	defer smartmeterHistoryMu.Unlock()

	daysAgo := day.DaysAgo
	originalDay, err := echonet.GetProperty(ctx, ip, eoj, ui.EnergyLogDayEPC, timeout)
	if err != nil {
		return fmt.Errorf("積算履歴収集日(EPC E5)を取得できませんでした: %w", err)
	}
	defer func() {
		// Restore even if the call was canceled midway, so the meter isn't
		// left pointing at the day we selected.
		_ = echonet.SetProperty(context.WithoutCancel(ctx), ip, eoj, ui.EnergyLogDayEPC, originalDay, timeout)
	}()

	// readLogs selects day d and reads its import and (if wantExport) export
	// logs. A log whose embedded day differs from d means 0xE5 didn't take
	// effect (e.g. another controller changed it in between, or the meter
	// ignores it), so it is reported as an error rather than shown under the
	// wrong date.
	readLogs := func(d int, wantExport bool) (imp, exp *ui.EnergyLog, err error) {
		if err := echonet.SetProperty(ctx, ip, eoj, ui.EnergyLogDayEPC, ui.EncodeEnergyLogDay(d), timeout); err != nil {
			return nil, nil, fmt.Errorf("積算履歴収集日(EPC E5)を%d日前に設定できませんでした: %w", d, err)
		}
		read := func(epc byte) (*ui.EnergyLog, error) {
			edt, err := echonet.GetProperty(ctx, ip, eoj, epc, timeout)
			return energyLogFromGet(epc, d, edt, err)
		}
		if imp, err = read(ui.NormalDirectionEnergyLogEPC); err != nil {
			return nil, nil, err
		}
		if wantExport {
			if exp, err = read(ui.ReverseDirectionEnergyLogEPC); err != nil {
				return nil, nil, err
			}
		}
		return imp, exp, nil
	}

	importLog, exportLog, err := readLogs(daysAgo, true)
	if err != nil {
		return err
	}
	if importLog == nil && exportLog == nil {
		return fmt.Errorf("積算電力量計測値履歴(EPC E2/E4)を取得できませんでした: メーターが対応していません")
	}

	// The following day's log only contributes its 00:00 reading; if it can't
	// be read for any reason (including a timeout), the 23:30 slot is simply
	// left without data rather than failing the whole day.
	var nextImport, nextExport *ui.EnergyLog
	if daysAgo > 0 {
		nextImport, nextExport, _ = readLogs(daysAgo-1, exportLog != nil)
	}

	var imports, exports *[ui.SlotsPerDay]*float64
	if importLog != nil {
		e := ui.SlotEnergiesKWh(*importLog, nextImport, coefficient, unitFactor)
		imports = &e
	}
	if exportLog != nil {
		e := ui.SlotEnergiesKWh(*exportLog, nextExport, coefficient, unitFactor)
		exports = &e
	}

	day.Slots = make([]smartmeterHistorySlot, ui.SlotsPerDay)
	for i := range ui.SlotsPerDay {
		slot := smartmeterHistorySlot{Time: fmt.Sprintf("%02d:%02d", i/2, i%2*30)}
		if imports != nil {
			slot.ImportKWh = imports[i]
		}
		if exports != nil {
			slot.ExportKWh = exports[i]
		}
		day.Slots[i] = slot
	}
	day.TotalImportKWh = sumKWh(imports)
	day.TotalExportKWh = sumKWh(exports)
	return nil
}

// energyLogFromGet interprets the result (edt, err) of reading the energy log
// EPC epc (0xE2 or 0xE4) after selecting collection day d. Only Get_SNA means
// the meter doesn't support the log (e.g. 0xE4 on an import-only meter) and
// yields (nil, nil); any other failure, such as a timeout or a canceled ctx,
// is returned as an error so it isn't mistaken for "no data".
func energyLogFromGet(epc byte, d int, edt []byte, err error) (*ui.EnergyLog, error) {
	if errors.Is(err, echonet.ErrPropertyNotAvailable) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("積算電力量計測値履歴(EPC %02X)を取得できませんでした: %w", epc, err)
	}
	log, ok := ui.DecodeEnergyLog(edt)
	if !ok {
		return nil, fmt.Errorf("EPC %02X の履歴データの形式が正しくありません", epc)
	}
	if log.Day != d {
		return nil, fmt.Errorf("メーターが返した履歴の日付(%d日前)が要求した日付(%d日前)と一致しませんでした。メーターが積算履歴収集日(EPC E5)の指定に対応していない可能性があります", log.Day, d)
	}
	return &log, nil
}

// sumKWh totals the slots that have data, returning nil when energies is nil
// or no slot has data.
func sumKWh(energies *[ui.SlotsPerDay]*float64) *float64 {
	if energies == nil {
		return nil
	}
	var total float64
	found := false
	for _, e := range energies {
		if e != nil {
			total += *e
			found = true
		}
	}
	if !found {
		return nil
	}
	total = math.Round(total*10000) / 10000
	return &total
}
