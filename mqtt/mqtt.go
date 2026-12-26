// Package mqtt provides MQTT communication functionality for Bambu Lab printers.
package mqtt

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"

	"github.com/asfrm/bambusdk-go/ams"
	"github.com/asfrm/bambusdk-go/filament"
	"github.com/asfrm/bambusdk-go/printerinfo"
	"github.com/asfrm/bambusdk-go/states"
)

// StateUpdateCallback is a callback function type for state updates.
type StateUpdateCallback func()

// MQTTClient defines the interface for MQTT communication with the printer.
type MQTTClient interface {
	IsConnected() bool
	Ready() bool
	SetPushallAggressive(enabled bool)
	SetStateUpdateCallback(callback StateUpdateCallback)
	GetUpdateChannel() <-chan struct{}
	GetLastCommandSent() time.Time
	Start() error
	Stop()
	Connect() error
	RequestFullState() bool
	GetLastPrintPercentage() int
	GetRemainingTime() int
	GetPrinterState() states.GcodeState
	GetCurrentState() states.PrintStatus
	GetPrintSpeed() int
	GetFileName() string
	GetLightState() string
	TurnLightOn() bool
	TurnLightOff() bool
	GetBedTemperature() float64
	GetNozzleTemperature() float64
	GetChamberTemperature() float64
	CurrentLayerNum() int
	TotalLayerNum() int
	NozzleDiameter() float64
	NozzleType() printerinfo.NozzleType
	GetFanGear() int
	GetPartFanSpeed() int
	GetAuxFanSpeed() int
	GetChamberFanSpeed() int
	Dump() map[string]any
	SendGcode(gcodeCommand any, gcodeCheck bool) (bool, error)
	SetBedTemperature(temperature int, override bool) bool
	SetNozzleTemperature(temperature int, override bool) bool
	SetPrintSpeedLevel(speedLevel int) bool
	SetPartFanSpeed(speed any) (bool, error)
	SetAuxFanSpeed(speed any) (bool, error)
	SetChamberFanSpeed(speed any) (bool, error)
	AutoHome() bool
	SetPartFanSpeedInt(speed int) bool
	SetAuxFanSpeedInt(speed int) bool
	SetChamberFanSpeedInt(speed int) bool
	StartPrint3MF(filename string, plateNumber any, useAMS bool, amsMapping []int, skipObjects []int, flowCalibration bool, bedType string) bool
	StopPrint() bool
	PausePrint() bool
	ResumePrint() bool
	SkipObjects(objList []int) bool
	GetSkippedObjects() []int
	SetPrinterFilament(filament filament.AMSFilamentSettings, color string, amsID, trayID int) bool
	LoadFilamentSpool() bool
	UnloadFilamentSpool() bool
	ResumeFilamentAction() bool
	Calibration(bedLeveling, motorNoiseCancellation, vibrationCompensation bool) bool
	SetNozzleInfo(nozzleType printerinfo.NozzleType, nozzleDiameter float64) bool
	ProcessAMS()
	AMSHub() *ams.AMSHub
	VTTray() filament.FilamentTray
	SubtaskName() string
	GcodeFile() string
	PrintErrorCode() int
	PrintType() string
	WifiSignal() string
	Reboot() bool
}

var (
	errorLog        = log.New(os.Stderr, "[ERROR] ", log.Ldate|log.Ltime|log.Lshortfile)
	infoLog         = log.New(os.Stdout, "[INFO] ", log.Ldate|log.Ltime)
	warnLog         = log.New(os.Stdout, "[WARN] ", log.Ldate|log.Ltime)
	gcodeParamRegex = regexp.MustCompile(`^[A-Z]-?\d*\.?\d+$`)
	gcodeCmdRegex   = regexp.MustCompile(`^[GM]\d+$`)
)

// PrinterMQTTClient handles MQTT communication with the printer.
type PrinterMQTTClient struct {
	hostname      string
	access        string
	username      string
	printerSerial string
	port          int
	timeout       int

	session      *mqttSession
	noReconnect  bool
	connectSlot  chan struct{}
	commandTopic string

	mu                sync.RWMutex
	data              map[string]any
	lastUpdate        int64
	lastAMS           time.Time
	pushallTimeout    int
	pushallAggressive bool

	amsHub      *ams.AMSHub
	strict      bool
	printerType printerinfo.PrinterType

	ready bool

	// Callback system for state updates
	onUpdateCallback StateUpdateCallback
	updateChannel    chan struct{}

	// Command timeout for publish operations (default: 2 seconds)
	commandTimeout time.Duration

	// lastCommandSent tracks when the last command was sent (for data receipt correlation)
	lastCommandSent time.Time

	// TLS configuration
	tlsConfig *tls.Config
}

// MQTTClientOption is a function type for configuring MQTT client options.
type MQTTClientOption func(*PrinterMQTTClient)

// WithTLSInsecureSkipVerify sets whether to skip TLS certificate verification.
// WARNING: Setting this to true makes the connection vulnerable to man-in-the-middle attacks.
// Only use for testing or when you understand the security implications.
func WithTLSInsecureSkipVerify(insecure bool) MQTTClientOption {
	return func(c *PrinterMQTTClient) {
		c.tlsConfig.InsecureSkipVerify = insecure
	}
}

// WithCommandTimeout sets the timeout for MQTT command publishing.
func WithCommandTimeout(timeout time.Duration) MQTTClientOption {
	return func(c *PrinterMQTTClient) {
		c.commandTimeout = timeout
	}
}

// NewPrinterMQTTClient creates a new MQTT client.
func NewPrinterMQTTClient(hostname, access, printerSerial string, username string, port, timeout, pushallTimeout int, pushallOnConnect, strict bool) *PrinterMQTTClient {
	return NewPrinterMQTTClientWithOptions(hostname, access, printerSerial, username, port, timeout, pushallTimeout, pushallOnConnect, strict,
		WithTLSInsecureSkipVerify(true),   // Default to insecure for backward compatibility
		WithCommandTimeout(5*time.Second)) // Increased timeout for better reliability
}

// NewPrinterMQTTClientWithOptions creates a new MQTT client with custom options.
func NewPrinterMQTTClientWithOptions(hostname, access, printerSerial string, username string, port, timeout, pushallTimeout int, pushallOnConnect, strict bool, opts ...MQTTClientOption) *PrinterMQTTClient {
	if username == "" {
		username = "bblp"
	}
	if port == 0 {
		port = 8883
	}
	if timeout == 0 {
		timeout = 60
	}
	if pushallTimeout == 0 {
		pushallTimeout = 60
	}

	c := &PrinterMQTTClient{
		hostname:          hostname,
		access:            access,
		username:          username,
		printerSerial:     printerSerial,
		port:              port,
		timeout:           timeout,
		commandTopic:      fmt.Sprintf("device/%s/request", printerSerial),
		data:              make(map[string]any),
		lastUpdate:        0,
		pushallTimeout:    pushallTimeout,
		pushallAggressive: pushallOnConnect,
		amsHub:            ams.NewAMSHub(),
		strict:            strict,
		printerType:       printerinfo.PrinterTypeUnknown,
		updateChannel:     make(chan struct{}, 10),
		commandTimeout:    5 * time.Second,
		connectSlot:       make(chan struct{}, 1),
		tlsConfig:         &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
	}

	// Apply options
	for _, opt := range opts {
		opt(c)
	}

	return c
}

// WithDeviceTrust enables certificate and identity verification for MQTT.
func WithDeviceTrust(roots *x509.CertPool, serverName string) MQTTClientOption {
	return func(c *PrinterMQTTClient) {
		c.tlsConfig.RootCAs = roots
		if roots != nil {
			c.tlsConfig.RootCAs = roots.Clone()
		}
		c.tlsConfig.ServerName = serverName
		c.tlsConfig.InsecureSkipVerify = false
	}
}

type mqttSession struct {
	client     mqtt.Client
	cancel     context.CancelFunc
	generation atomic.Uint64
}

func (c *PrinterMQTTClient) newSession() *mqttSession {
	ctx, cancel := context.WithCancel(context.Background()) // #nosec G118 -- stopSession cancels the connection lifetime, including reconnects.
	session := &mqttSession{cancel: cancel}
	options := mqtt.NewClientOptions()
	options.AddBroker("tls://" + net.JoinHostPort(c.hostname, strconv.Itoa(c.port)))
	options.SetUsername(c.username)
	options.SetPassword(c.access)
	options.SetClientID(c.printerSerial)
	options.SetAutoReconnect(!c.noReconnect)
	options.SetConnectTimeout(time.Duration(c.timeout) * time.Second)
	options.SetWriteTimeout(c.commandTimeout)
	options.SetConnectionLostHandler(c.onConnectionLost)
	options.SetOnConnectHandler(c.onConnect)
	options.SetDefaultPublishHandler(c.onMessage)
	options.SetCustomOpenConnectionFn(func(broker *url.URL, _ mqtt.ClientOptions) (net.Conn, error) {
		dialer := &tls.Dialer{
			NetDialer: &net.Dialer{Timeout: time.Duration(c.timeout) * time.Second},
			Config:    c.tlsConfig,
		}
		conn, err := dialer.DialContext(ctx, "tcp", broker.Host)
		if err != nil {
			return nil, err
		}
		session.generation.Add(1)
		return &sessionConn{Conn: conn, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}, nil
	})
	session.client = mqtt.NewClient(options)
	return session
}

type sessionConn struct {
	net.Conn
	stop func() bool
}

func (c *sessionConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (c *PrinterMQTTClient) currentSession() *mqttSession {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.session
}

// SetAutoReconnect configures the next MQTT session. A caller that owns session
// replacement can disable reconnects to keep pending writes on one connection.
func (c *PrinterMQTTClient) SetAutoReconnect(enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.noReconnect = !enabled
}

// IsConnected checks whether the MQTT transport is open.
func (c *PrinterMQTTClient) IsConnected() bool {
	session := c.currentSession()
	return session != nil && session.client.IsConnectionOpen()
}

// Ready checks if the client has received data.
func (c *PrinterMQTTClient) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.ready && len(c.data) > 0
}

// SetPushallAggressive sets whether to send pushall/info requests on connect.
func (c *PrinterMQTTClient) SetPushallAggressive(enabled bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pushallAggressive = enabled
}

// SetStateUpdateCallback sets a callback function to be called on each state update.
// Only one callback can be registered at a time.
func (c *PrinterMQTTClient) SetStateUpdateCallback(callback StateUpdateCallback) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onUpdateCallback = callback
}

// GetUpdateChannel returns a channel that receives a signal on each state update.
// The caller is responsible for reading from the channel to prevent blocking.
func (c *PrinterMQTTClient) GetUpdateChannel() <-chan struct{} {
	return c.updateChannel
}

// GetLastCommandSent returns the timestamp when the last command was sent.
// This can be used to correlate command sends with data receipts on the report topic.
func (c *PrinterMQTTClient) GetLastCommandSent() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastCommandSent
}

// triggerUpdateCallbacks triggers the callback and sends to the update channel.
func (c *PrinterMQTTClient) triggerUpdateCallbacks() {
	c.mu.RLock()
	callback := c.onUpdateCallback
	c.mu.RUnlock()

	if callback != nil {
		callback()
	}

	// Non-blocking send to channel
	select {
	case c.updateChannel <- struct{}{}:
	default:
		// Channel full, skip this update to avoid blocking
	}
}

// Connect connects to the MQTT server.
func (c *PrinterMQTTClient) Connect() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(c.timeout)*time.Second)
	defer cancel()
	return c.ConnectWithContext(ctx)
}

// ConnectWithContext cancels dialing, TLS and MQTT negotiation if ctx ends.
func (c *PrinterMQTTClient) ConnectWithContext(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.connectSlot <- struct{}{}:
	}
	defer func() { <-c.connectSlot }()
	if err := ctx.Err(); err != nil {
		return err
	}

	c.mu.Lock()
	session := c.session
	if session != nil {
		c.mu.Unlock()
		if session.client.IsConnectionOpen() {
			return nil
		}
		return mqtt.ErrNotConnected
	}
	session = c.newSession()
	c.session = session
	c.mu.Unlock()
	stop := context.AfterFunc(ctx, session.cancel)
	token := session.client.Connect()
	select {
	case <-token.Done():
	case <-ctx.Done():
	}
	if !stop() || ctx.Err() != nil {
		c.stopSession(session)
		return ctx.Err()
	}
	if err := token.Error(); err != nil {
		c.stopSession(session)
		return err
	}
	if c.currentSession() != session {
		return mqtt.ErrNotConnected
	}
	return nil
}

// Start starts the MQTT client loop.
func (c *PrinterMQTTClient) Start() error {
	return c.Connect()
}

// Stop stops the MQTT client.
func (c *PrinterMQTTClient) Stop() {
	if session := c.currentSession(); session != nil {
		c.stopSession(session)
	}
}

func (c *PrinterMQTTClient) stopSession(session *mqttSession) {
	c.mu.Lock()
	if c.session != session {
		c.mu.Unlock()
		return
	}
	session.cancel()
	c.session = nil
	c.data = make(map[string]any)
	c.ready = false
	c.lastAMS = time.Time{}
	c.amsHub = ams.NewAMSHub()
	c.mu.Unlock()
	// The lifetime context closes or bars all sockets immediately. Paho can
	// finish cleaning up its connection and workers independently.
	go session.client.Disconnect(0)
}

// onConnect is called when connected to MQTT.
func (c *PrinterMQTTClient) onConnect(client mqtt.Client) {
	infoLog.Println("Connected to MQTT server")
	reportTopic := fmt.Sprintf("device/%s/report", c.printerSerial)
	token := client.Subscribe(reportTopic, 1, nil)
	if !token.WaitTimeout(c.commandTimeout) {
		warnLog.Println("Timed out subscribing to printer reports")
		return
	}
	if err := token.Error(); err != nil {
		errorLog.Printf("Failed to subscribe to printer reports: %v", err)
		return
	}

	c.mu.RLock()
	aggressive := c.pushallAggressive && c.session != nil && c.session.client == client
	c.mu.RUnlock()
	if aggressive {
		c.pushall()
	}

	infoLog.Println("Connection handshake completed")
}

// onConnectionLost is called when connection is lost.
func (c *PrinterMQTTClient) onConnectionLost(client mqtt.Client, err error) {
	c.mu.Lock()
	if c.session != nil && c.session.client == client {
		c.data = make(map[string]any)
		c.ready = false
		c.lastAMS = time.Time{}
		c.amsHub = ams.NewAMSHub()
	}
	c.mu.Unlock()
	errorLog.Printf("Connection lost: %v", err)
}

// onMessage handles incoming MQTT messages.
func (c *PrinterMQTTClient) onMessage(client mqtt.Client, msg mqtt.Message) {
	var doc map[string]any
	if err := json.Unmarshal(msg.Payload(), &doc); err != nil {
		errorLog.Printf("Failed to parse message: %v", err)
		return
	}

	c.updateReport(client, doc)
}

// updateReport merges a report into the current session snapshot.
func (c *PrinterMQTTClient) updateReport(client mqtt.Client, doc map[string]any) {
	c.mu.Lock()
	if client != nil && (c.session == nil || c.session.client != client) {
		c.mu.Unlock()
		return
	}

	report, _ := doc["print"].(map[string]any)
	if raw, exists := report["ams"]; exists {
		c.lastAMS = time.Time{}
		info, valid := raw.(map[string]any)
		c.amsHub = parseAMSHub(info)
		if valid {
			c.lastAMS = time.Now()
		}
	}
	for k, v := range doc {
		if existing, ok := c.data[k]; ok {
			if existingMap, ok := existing.(map[string]any); ok {
				if newMap, ok := v.(map[string]any); ok {
					maps.Copy(existingMap, cloneReportValue(newMap).(map[string]any))
					continue
				}
			}
		}
		c.data[k] = cloneReportValue(v)
	}

	c.ready = true
	c.mu.Unlock()

	// Trigger state update callbacks
	c.triggerUpdateCallbacks()
}

// getPrintValue gets a value from the "print" section.
func (c *PrinterMQTTClient) getPrintValue(key string, defaultValue any) any {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if printData, ok := c.data["print"].(map[string]any); ok {
		if val, ok := printData[key]; ok {
			return cloneReportValue(val)
		}
	}
	return defaultValue
}

// getFloat64 safely extracts a float64 value from the "print" section.
// It handles int, float64, and string types, converting them to float64.
// Returns defaultValue if the key doesn't exist or conversion fails.
func (c *PrinterMQTTClient) getFloat64(key string, defaultValue float64) float64 {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if printData, ok := c.data["print"].(map[string]any); ok {
		if val, ok := printData[key]; ok {
			switch v := val.(type) {
			case float64:
				return v
			case int:
				return float64(v)
			case int64:
				return float64(v)
			case string:
				if parsed, err := strconv.ParseFloat(v, 64); err == nil {
					return parsed
				}
			case json.Number:
				if parsed, err := v.Float64(); err == nil {
					return parsed
				}
			}
		}
	}
	return defaultValue
}

// getInt safely extracts an int value from the "print" section.
// It handles int, float64, and string types, converting them to int.
// Returns defaultValue if the key doesn't exist or conversion fails.
func (c *PrinterMQTTClient) getInt(key string, defaultValue int) int {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if printData, ok := c.data["print"].(map[string]any); ok {
		if val, ok := printData[key]; ok {
			switch v := val.(type) {
			case float64:
				return int(v)
			case int:
				return v
			case int64:
				return int(v)
			case string:
				if parsed, err := strconv.Atoi(v); err == nil {
					return parsed
				}
			case json.Number:
				if parsed, err := v.Int64(); err == nil {
					return int(parsed)
				}
			}
		}
	}
	return defaultValue
}

// getString safely extracts a string value from the "print" section.
// It handles string types and converts other types to string if possible.
// Returns defaultValue if the key doesn't exist or conversion fails.
func (c *PrinterMQTTClient) getString(key string, defaultValue string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if printData, ok := c.data["print"].(map[string]any); ok {
		if val, ok := printData[key]; ok {
			switch v := val.(type) {
			case string:
				return v
			case float64:
				return fmt.Sprintf("%v", v)
			case int:
				return fmt.Sprintf("%d", v)
			case bool:
				return fmt.Sprintf("%v", v)
			}
		}
	}
	return defaultValue
}

// getPrintMap safely gets the "print" map for nested access.
// Returns nil if not available.
func (c *PrinterMQTTClient) getPrintMap() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if printData, ok := c.data["print"].(map[string]any); ok {
		return cloneReportValue(printData).(map[string]any)
	}
	return nil
}

// ErrPublishUncertain means the command was handed to the MQTT transport
// and its delivery cannot be determined. Do not retry a start automatically.
var ErrPublishUncertain = errors.New("MQTT publish outcome is uncertain")

func (c *PrinterMQTTClient) publishCommand(payload map[string]any) bool {
	if err := c.publishCommandWithContext(context.Background(), payload); err != nil {
		errorLog.Printf("Command publish error: %v", err)
		return false
	}
	return true
}

func (c *PrinterMQTTClient) publishCommandWithContext(ctx context.Context, payload map[string]any) error {
	ctx, cancel := context.WithTimeout(ctx, c.commandTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	session := c.currentSession()
	if session == nil {
		return mqtt.ErrNotConnected
	}
	generation := session.generation.Load()
	if !session.client.IsConnectionOpen() {
		return mqtt.ErrNotConnected
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	// Paho can block inside Publish before returning its token. Retiring this
	// session on cancellation prevents queued work from using a later socket.
	result := make(chan error, 1)
	const (
		pending = iota
		handedOff
		cancelled
	)
	var state atomic.Int32
	go func() {
		if ctx.Err() != nil || !state.CompareAndSwap(pending, handedOff) {
			return
		}
		token := session.client.Publish(c.commandTopic, 0, false, data)
		select {
		case <-token.Done():
			result <- token.Error()
		case <-ctx.Done():
		}
	}()
	select {
	case err = <-result:
	case <-ctx.Done():
		if state.CompareAndSwap(pending, cancelled) {
			return ctx.Err()
		}
		select {
		case err = <-result:
		default:
			c.stopSession(session)
			return fmt.Errorf("%w: %w", ErrPublishUncertain, ctx.Err())
		}
	}

	if err != nil {
		if errors.Is(err, mqtt.ErrNotConnected) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrPublishUncertain, err)
	}
	// Paho can return a successful QoS 0 token while reconnecting without
	// sending the packet. Only confirm completion on the original connection.
	if !session.client.IsConnectionOpen() || session.generation.Load() != generation {
		return fmt.Errorf("%w: %w", ErrPublishUncertain, mqtt.ErrNotConnected)
	}
	c.mu.Lock()
	c.lastCommandSent = time.Now()
	c.mu.Unlock()
	return nil
}

func (c *PrinterMQTTClient) pushall() bool {
	return c.RequestFullStateWithContext(context.Background()) == nil
}

// RequestFullState requests a full state update from the printer.
func (c *PrinterMQTTClient) RequestFullState() bool {
	return c.pushall()
}

// RequestFullStateWithContext requests full telemetry within ctx.
func (c *PrinterMQTTClient) RequestFullStateWithContext(ctx context.Context) error {
	return c.publishCommandWithContext(ctx, map[string]any{
		"pushing": map[string]any{"command": "pushall"},
	})
}

// GetLastPrintPercentage gets the print completion percentage.
func (c *PrinterMQTTClient) GetLastPrintPercentage() int {
	return c.getInt("mc_percent", 0)
}

// GetRemainingTime gets the remaining print time in seconds.
func (c *PrinterMQTTClient) GetRemainingTime() int {
	return c.getInt("mc_remaining_time", 0)
}

// GetPrinterState gets the printer G-code state.
func (c *PrinterMQTTClient) GetPrinterState() states.GcodeState {
	state := c.getString("gcode_state", "")
	return states.ParseGcodeState(state)
}

// GetCurrentState gets the current printer status.
func (c *PrinterMQTTClient) GetCurrentState() states.PrintStatus {
	status := c.getInt("stg_cur", -1)
	return states.ParsePrintStatus(status)
}

// GetPrintSpeed gets the print speed.
func (c *PrinterMQTTClient) GetPrintSpeed() int {
	return c.getInt("spd_mag", 100)
}

// GetFileName gets the current/last print file name.
func (c *PrinterMQTTClient) GetFileName() string {
	return c.getString("gcode_file", "")
}

// GetLightState gets the printer light state.
func (c *PrinterMQTTClient) GetLightState() string {
	lightsReport := c.getPrintValue("lights_report", []any{})
	if lightsReport == nil {
		return "unknown"
	}

	lights, ok := lightsReport.([]any)
	if !ok || len(lights) == 0 {
		return "unknown"
	}

	if light, ok := lights[0].(map[string]any); ok {
		if mode, ok := light["mode"].(string); ok {
			return mode
		}
	}
	return "unknown"
}

// TurnLightOn turns on the printer light.
func (c *PrinterMQTTClient) TurnLightOn() bool {
	return c.SendControlWithContext(context.Background(), "light_on") == nil
}

// TurnLightOff turns off the printer light.
func (c *PrinterMQTTClient) TurnLightOff() bool {
	return c.SendControlWithContext(context.Background(), "light_off") == nil
}

// GetBedTemperature gets the bed temperature.
func (c *PrinterMQTTClient) GetBedTemperature() float64 {
	return c.getFloat64("bed_temper", 0.0)
}

// GetNozzleTemperature gets the nozzle temperature.
func (c *PrinterMQTTClient) GetNozzleTemperature() float64 {
	return c.getFloat64("nozzle_temper", 0.0)
}

// GetChamberTemperature gets the chamber temperature.
func (c *PrinterMQTTClient) GetChamberTemperature() float64 {
	temp := c.getFloat64("chamber_temper", -999.0)
	if temp != -999.0 {
		return temp
	}

	// Fallback to device.ctc.info.temp
	printMap := c.getPrintMap()
	if printMap == nil {
		return 0.0
	}

	if device, ok := printMap["device"].(map[string]any); ok {
		if ctc, ok := device["ctc"].(map[string]any); ok {
			if info, ok := ctc["info"].(map[string]any); ok {
				if t, ok := info["temp"].(float64); ok {
					return t
				}
			}
		}
	}
	return 0.0
}

// CurrentLayerNum gets the current layer number.
func (c *PrinterMQTTClient) CurrentLayerNum() int {
	return c.getInt("layer_num", 0)
}

// TotalLayerNum gets the total layer number.
func (c *PrinterMQTTClient) TotalLayerNum() int {
	return c.getInt("total_layer_num", 0)
}

// NozzleDiameter gets the nozzle diameter.
func (c *PrinterMQTTClient) NozzleDiameter() float64 {
	return c.getFloat64("nozzle_diameter", 0.4)
}

// NozzleType gets the nozzle type.
func (c *PrinterMQTTClient) NozzleType() printerinfo.NozzleType {
	nozzleType := c.getString("nozzle_type", "stainless_steel")
	return printerinfo.ParseNozzleType(nozzleType)
}

// GetFanGear gets the consolidated fan value.
func (c *PrinterMQTTClient) GetFanGear() int {
	return c.getInt("fan_gear", 0)
}

// GetPartFanSpeed gets the part fan speed.
func (c *PrinterMQTTClient) GetPartFanSpeed() int {
	return c.GetFanGear() % 256
}

// GetAuxFanSpeed gets the auxiliary fan speed.
func (c *PrinterMQTTClient) GetAuxFanSpeed() int {
	return (c.GetFanGear() >> 8) % 256
}

// GetChamberFanSpeed gets the chamber fan speed.
func (c *PrinterMQTTClient) GetChamberFanSpeed() int {
	return c.GetFanGear() >> 16
}

// Dump returns the current data dump.
func (c *PrinterMQTTClient) Dump() map[string]any {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return cloneReportValue(c.data).(map[string]any)
}

// Report values come from JSON and may contain maps nested in slices.
func cloneReportValue(value any) any {
	switch value := value.(type) {
	case map[string]any:
		clone := make(map[string]any, len(value))
		for key, element := range value {
			clone[key] = cloneReportValue(element)
		}
		return clone
	case []any:
		clone := make([]any, len(value))
		for i, element := range value {
			clone[i] = cloneReportValue(element)
		}
		return clone
	default:
		return value
	}
}

// isValidGcode checks if a line is a valid G-code command.
func isValidGcode(line string) bool {
	// Remove comments
	parts := strings.Split(line, ";")
	line = strings.TrimSpace(parts[0])

	if line == "" {
		return false
	}

	// Check if starts with G or M
	if !strings.HasPrefix(line, "G") && !strings.HasPrefix(line, "M") {
		return false
	}

	// Check for proper parameter formatting
	tokens := strings.Fields(line)

	for i, token := range tokens {
		if i == 0 {
			if !gcodeCmdRegex.MatchString(token) {
				return false
			}
		} else {
			if !gcodeParamRegex.MatchString(token) {
				return false
			}
		}
	}

	return true
}

// sendGcodeLine sends a single G-code line.
func (c *PrinterMQTTClient) sendGcodeLine(gcodeCommand string) bool {
	return c.sendGcodeLineWithContext(context.Background(), gcodeCommand) == nil
}

func (c *PrinterMQTTClient) sendGcodeLineWithContext(ctx context.Context, gcodeCommand string) error {
	return c.publishCommandWithContext(ctx, map[string]any{
		"print": map[string]any{
			"sequence_id": "0",
			"command":     "gcode_line",
			"param":       gcodeCommand,
		},
	})
}

// SendGcode sends G-code command(s) to the printer.
func (c *PrinterMQTTClient) SendGcode(gcodeCommand any, gcodeCheck bool) (bool, error) {
	switch cmd := gcodeCommand.(type) {
	case string:
		if gcodeCheck && !isValidGcode(cmd) {
			return false, fmt.Errorf("invalid G-code command: %s", cmd)
		}
		return c.sendGcodeLine(cmd), nil
	case []string:
		if gcodeCheck {
			for _, g := range cmd {
				if !isValidGcode(g) {
					return false, fmt.Errorf("invalid G-code command: %s", g)
				}
			}
		}
		return c.sendGcodeLine(strings.Join(cmd, "\n")), nil
	default:
		return false, fmt.Errorf("invalid gcode command type")
	}
}

// SetBedTemperature sets the bed temperature.
func (c *PrinterMQTTClient) SetBedTemperature(temperature int, override bool) bool {
	if temperature < 40 && !override {
		warnLog.Printf("Attempting to set low bed temperature (%d). Use override=true to force.", temperature)
		return false
	}
	return c.sendGcodeLine(fmt.Sprintf("M190 S%d", temperature))
}

// SetNozzleTemperature sets the nozzle temperature.
func (c *PrinterMQTTClient) SetNozzleTemperature(temperature int, override bool) bool {
	if temperature < 60 && !override {
		warnLog.Printf("Attempting to set low nozzle temperature (%d). Use override=true to force.", temperature)
		return false
	}
	return c.sendGcodeLine(fmt.Sprintf("M109 S%d", temperature))
}

// SetPrintSpeedLevel sets the print speed level (0-3).
func (c *PrinterMQTTClient) SetPrintSpeedLevel(speedLevel int) bool {
	if speedLevel < 0 || speedLevel > 3 {
		errorLog.Printf("Invalid speed level: %d (must be 0-3)", speedLevel)
		return false
	}

	return c.publishCommand(map[string]any{
		"print": map[string]any{
			"command": "print_speed",
			"param":   fmt.Sprintf("%d", speedLevel),
		},
	})
}

// SetPartFanSpeed sets the part fan speed (0-255 or 0.0-1.0).
func (c *PrinterMQTTClient) SetPartFanSpeed(speed any) (bool, error) {
	return c.setFanSpeed(speed, 1)
}

// SetAuxFanSpeed sets the auxiliary fan speed (0-255 or 0.0-1.0).
func (c *PrinterMQTTClient) SetAuxFanSpeed(speed any) (bool, error) {
	return c.setFanSpeed(speed, 2)
}

// SetChamberFanSpeed sets the chamber fan speed (0-255 or 0.0-1.0).
func (c *PrinterMQTTClient) SetChamberFanSpeed(speed any) (bool, error) {
	return c.setFanSpeed(speed, 3)
}

// setFanSpeed sets a fan speed.
func (c *PrinterMQTTClient) setFanSpeed(speed any, fanNum int) (bool, error) {
	var speedInt int

	switch s := speed.(type) {
	case int:
		if s < 0 || s > 255 {
			return false, fmt.Errorf("fan speed %d is not between 0 and 255", s)
		}
		speedInt = s
	case float64:
		if s < 0 || s > 1 {
			return false, fmt.Errorf("fan speed %f is not between 0 and 1", s)
		}
		speedInt = int(255 * s)
	default:
		return false, fmt.Errorf("fan speed must be int or float")
	}

	return c.sendGcodeLine(fmt.Sprintf("M106 P%d S%d", fanNum, speedInt)), nil
}

// AutoHome homes the printer.
func (c *PrinterMQTTClient) AutoHome() bool {
	return c.sendGcodeLine("G28")
}

// SetPartFanSpeedInt sets the part fan speed (0-255).
func (c *PrinterMQTTClient) SetPartFanSpeedInt(speed int) bool {
	_, err := c.SetPartFanSpeed(speed)
	if err != nil {
		errorLog.Printf("Failed to set part fan speed: %v", err)
		return false
	}
	return true
}

// SetAuxFanSpeedInt sets the aux fan speed (0-255).
func (c *PrinterMQTTClient) SetAuxFanSpeedInt(speed int) bool {
	_, err := c.SetAuxFanSpeed(speed)
	if err != nil {
		errorLog.Printf("Failed to set aux fan speed: %v", err)
		return false
	}
	return true
}

// SetChamberFanSpeedInt sets the chamber fan speed (0-255).
func (c *PrinterMQTTClient) SetChamberFanSpeedInt(speed int) bool {
	_, err := c.SetChamberFanSpeed(speed)
	if err != nil {
		errorLog.Printf("Failed to set chamber fan speed: %v", err)
		return false
	}
	return true
}

// StartPrint3MF starts printing a 3MF file using the exact Bambu Lab "project_file" command.
// This is the same payload format used by Bambu Studio and Handy to trigger print jobs.
//
// Parameters:
//   - filename: Name of the 3MF file on the FTP server
//   - plateNumber: Plate number (int) or plate path (string), defaults to "Metadata/plate_1.gcode"
//   - useAMS: Whether to use AMS filament system
//   - amsMapping: AMS slot mapping (e.g., [0] for first slot)
//   - skipObjects: List of object indices to skip (optional)
//   - flowCalibration: Whether to enable flow calibration
//   - bedType: Bed type string (e.g., "textured_plate", "smooth_plate")
func (c *PrinterMQTTClient) StartPrint3MF(filename string, plateNumber any, useAMS bool, amsMapping []int, skipObjects []int, flowCalibration bool, bedType string) bool {
	if err := c.StartPrint3MFWithContext(context.Background(), filename, plateNumber, useAMS, amsMapping, skipObjects, flowCalibration, bedType); err != nil {
		errorLog.Printf("Print start publish error: %v", err)
		return false
	}
	return true
}

// StartPrint3MFWithContext publishes the print start within ctx.
func (c *PrinterMQTTClient) StartPrint3MFWithContext(ctx context.Context, filename string, plateNumber any, useAMS bool, amsMapping []int, skipObjects []int, flowCalibration bool, bedType string) error {
	var plateLocation string

	switch pn := plateNumber.(type) {
	case int:
		plateLocation = fmt.Sprintf("Metadata/plate_%d.gcode", pn)
	case string:
		plateLocation = pn
	default:
		plateLocation = "Metadata/plate_1.gcode"
	}

	if bedType == "" {
		bedType = "textured_plate"
	}

	payload := map[string]any{
		"print": map[string]any{
			"command":        "project_file",
			"param":          plateLocation,
			"file":           filename,
			"bed_leveling":   true,
			"bed_type":       bedType,
			"flow_cali":      flowCalibration,
			"vibration_cali": true,
			"url":            fmt.Sprintf("ftp:///%s", filename),
			"layer_inspect":  false,
			"sequence_id":    "10000000",
			"use_ams":        useAMS,
			"ams_mapping":    amsMapping,
		},
	}

	if len(skipObjects) > 0 {
		if printMap, ok := payload["print"].(map[string]any); ok {
			printMap["skip_objects"] = skipObjects
		}
	}

	return c.publishCommandWithContext(ctx, payload)
}

// StopPrint stops the current print.
func (c *PrinterMQTTClient) StopPrint() bool {
	return c.SendControlWithContext(context.Background(), "stop") == nil
}

// PausePrint pauses the current print.
func (c *PrinterMQTTClient) PausePrint() bool {
	return c.SendControlWithContext(context.Background(), "pause") == nil
}

// ResumePrint resumes a paused print.
func (c *PrinterMQTTClient) ResumePrint() bool {
	return c.SendControlWithContext(context.Background(), "resume") == nil
}

// SendControlWithContext publishes a printer control within ctx.
func (c *PrinterMQTTClient) SendControlWithContext(ctx context.Context, action string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch action {
	case "pause", "resume", "stop":
		if action == "pause" && c.GetPrinterState() == states.GcodeStatePause ||
			action == "resume" && c.GetPrinterState() == states.GcodeStateRunning {
			return nil
		}
		return c.publishCommandWithContext(ctx, map[string]any{"print": map[string]any{"command": action}})
	case "home", "g28":
		return c.sendGcodeLineWithContext(ctx, "G28")
	case "light_on", "light_off":
		return c.publishCommandWithContext(ctx, map[string]any{"system": map[string]any{"led_mode": strings.TrimPrefix(action, "light_")}})
	default:
		return fmt.Errorf("unsupported printer action %q", action)
	}
}

// SkipObjects skips objects during printing.
func (c *PrinterMQTTClient) SkipObjects(objList []int) bool {
	return c.publishCommand(map[string]any{
		"print": map[string]any{
			"command":  "skip_objects",
			"obj_list": objList,
		},
	})
}

// GetSkippedObjects gets the list of skipped objects.
func (c *PrinterMQTTClient) GetSkippedObjects() []int {
	objs := c.getPrintValue("s_obj", []any{})
	result := []int{}

	if objList, ok := objs.([]any); ok {
		for _, o := range objList {
			switch v := o.(type) {
			case float64:
				result = append(result, int(v))
			case int:
				result = append(result, v)
			case int64:
				result = append(result, int(v))
			case string:
				if parsed, err := strconv.Atoi(v); err == nil {
					result = append(result, parsed)
				}
			}
		}
	}
	return result
}

// SetPrinterFilament sets the printer filament settings.
func (c *PrinterMQTTClient) SetPrinterFilament(filament filament.AMSFilamentSettings, color string, amsID, trayID int) bool {
	// Validate AMS ID (0-3 for up to 4 AMS units)
	if amsID < 0 || amsID > 3 {
		errorLog.Printf("Invalid AMS ID: %d (must be 0-3)", amsID)
		return false
	}

	// Validate tray ID (0-3 for 4 slots per AMS)
	if trayID < 0 || trayID > 3 {
		errorLog.Printf("Invalid tray ID: %d (must be 0-3)", trayID)
		return false
	}

	if len(color) != 6 {
		errorLog.Println("Color must be a 6 character hex code")
		return false
	}

	return c.publishCommand(map[string]any{
		"print": map[string]any{
			"command":         "ams_filament_setting",
			"ams_id":          amsID,
			"tray_id":         trayID,
			"tray_info_idx":   filament.TrayInfoIdx,
			"tray_color":      strings.ToUpper(color) + "FF",
			"nozzle_temp_min": filament.NozzleTempMin,
			"nozzle_temp_max": filament.NozzleTempMax,
			"tray_type":       filament.TrayType,
		},
	})
}

// LoadFilamentSpool loads filament from the spool.
func (c *PrinterMQTTClient) LoadFilamentSpool() bool {
	return c.publishCommand(map[string]any{
		"print": map[string]any{
			"command":   "ams_change_filament",
			"target":    255,
			"curr_temp": 215,
			"tar_temp":  215,
		},
	})
}

// UnloadFilamentSpool unloads filament from the spool.
func (c *PrinterMQTTClient) UnloadFilamentSpool() bool {
	return c.publishCommand(map[string]any{
		"print": map[string]any{
			"command":   "ams_change_filament",
			"target":    254,
			"curr_temp": 215,
			"tar_temp":  215,
		},
	})
}

// ResumeFilamentAction resumes the filament action.
func (c *PrinterMQTTClient) ResumeFilamentAction() bool {
	return c.publishCommand(map[string]any{
		"print": map[string]any{
			"command": "ams_control",
			"param":   "resume",
		},
	})
}

// Calibration starts printer calibration.
func (c *PrinterMQTTClient) Calibration(bedLeveling, motorNoiseCancellation, vibrationCompensation bool) bool {
	bitmask := 0

	if bedLeveling {
		bitmask |= 1 << 1
	}
	if vibrationCompensation {
		bitmask |= 1 << 2
	}
	if motorNoiseCancellation {
		bitmask |= 1 << 3
	}

	return c.publishCommand(map[string]any{
		"print": map[string]any{
			"command": "calibration",
			"option":  bitmask,
		},
	})
}

// SetNozzleInfo sets the nozzle information.
func (c *PrinterMQTTClient) SetNozzleInfo(nozzleType printerinfo.NozzleType, nozzleDiameter float64) bool {
	return c.publishCommand(map[string]any{
		"system": map[string]any{
			"accessory_type":  "nozzle",
			"command":         "set_accessories",
			"nozzle_diameter": nozzleDiameter,
			"nozzle_type":     nozzleType.String(),
		},
	})
}

// ProcessAMS processes AMS information from the data.
func (c *PrinterMQTTClient) ProcessAMS() {
	c.mu.Lock()
	defer c.mu.Unlock()
	printData, _ := c.data["print"].(map[string]any)
	amsInfo, _ := printData["ams"].(map[string]any)
	c.amsHub = parseAMSHub(amsInfo)
}

func parseAMSHub(amsInfo map[string]any) *ams.AMSHub {
	hub := ams.NewAMSHub()

	amsExistBits, ok := amsInfo["ams_exist_bits"].(string)
	if !ok || amsExistBits == "0" {
		return hub
	}

	amsUnits, ok := amsInfo["ams"].([]any)
	if !ok {
		return hub
	}

	for k, amsUnit := range amsUnits {
		if amsData, ok := amsUnit.(map[string]any); ok {
			// Parse humidity (can be string or float64)
			humidity := 0
			if h, ok := amsData["humidity"]; ok {
				switch v := h.(type) {
				case float64:
					humidity = int(v)
				case string:
					_, _ = fmt.Sscanf(v, "%d", &humidity)
				case int:
					humidity = v
				}
			}
			// Parse temperature (can be string or float64)
			temp := 0.0
			if t, ok := amsData["temp"]; ok {
				switch v := t.(type) {
				case float64:
					temp = v
				case string:
					_, _ = fmt.Sscanf(v, "%f", &temp)
				case int:
					temp = float64(v)
				}
			}
			// Parse ID (can be string or float64)
			id := k
			if i, ok := amsData["id"]; ok {
				switch v := i.(type) {
				case float64:
					id = int(v)
				case string:
					_, _ = fmt.Sscanf(v, "%d", &id)
				case int:
					id = v
				}
			}

			amsUnit := ams.NewAMS(humidity, temp)

			if trays, ok := amsData["tray"].([]any); ok {
				for _, tray := range trays {
					if trayData, ok := tray.(map[string]any); ok {
						// Parse tray ID (can be string or float64)
						trayID := 0
						if tid, ok := trayData["id"]; ok {
							switch v := tid.(type) {
							case float64:
								trayID = int(v)
							case string:
								_, _ = fmt.Sscanf(v, "%d", &trayID)
							case int:
								trayID = v
							}
						}
						if _, ok := trayData["n"]; ok {
							trayInfo := filament.FilamentTrayFromDict(trayData)
							amsUnit.SetFilamentTray(trayID, &trayInfo)
						}
					}
				}
			}

			hub.Set(id, amsUnit)
		}
	}
	return hub
}

// AMSHub returns the AMS hub.
func (c *PrinterMQTTClient) AMSHub() *ams.AMSHub {
	hub, _ := c.AMSSnapshot()
	return hub
}

// AMSSnapshot returns the trays and their report timestamp together.
func (c *PrinterMQTTClient) AMSSnapshot() (*ams.AMSHub, time.Time) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	hub := ams.NewAMSHub()
	for id, unit := range c.amsHub.AMSHub {
		copyUnit := ams.NewAMS(unit.Humidity, unit.Temperature)
		for slot, tray := range unit.FilamentTrays {
			copyTray := *tray
			copyTray.Cols = slices.Clone(tray.Cols)
			copyUnit.SetFilamentTray(slot, &copyTray)
		}
		hub.Set(id, copyUnit)
	}
	return hub, c.lastAMS
}

// VTTray gets the external spool filament tray.
func (c *PrinterMQTTClient) VTTray() filament.FilamentTray {
	trayData := c.getPrintValue("vt_tray", nil)
	if trayData == nil {
		return filament.FilamentTray{}
	}

	if trayMap, ok := trayData.(map[string]any); ok {
		return filament.FilamentTrayFromDict(trayMap)
	}
	return filament.FilamentTray{}
}

// SubtaskName gets the current subtask name.
func (c *PrinterMQTTClient) SubtaskName() string {
	return c.getString("subtask_name", "")
}

// GcodeFile gets the current gcode file name.
func (c *PrinterMQTTClient) GcodeFile() string {
	return c.getString("gcode_file", "")
}

// PrintErrorCode gets the print error code.
func (c *PrinterMQTTClient) PrintErrorCode() int {
	return c.getInt("print_error", 0)
}

// PrintType gets the print type (cloud/local).
func (c *PrinterMQTTClient) PrintType() string {
	return c.getString("print_type", "")
}

// WifiSignal gets the WiFi signal strength in dBm.
func (c *PrinterMQTTClient) WifiSignal() string {
	return c.getString("wifi_signal", "")
}

// Reboot reboots the printer.
func (c *PrinterMQTTClient) Reboot() bool {
	warnLog.Println("Sending reboot command!")
	return c.publishCommand(map[string]any{
		"system": map[string]any{
			"command": "reboot",
		},
	})
}

// LastAMSReport is the most recent report containing actual tray data.
// Progress-only deltas do not refresh its timestamp.
func (c *PrinterMQTTClient) LastAMSReport() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastAMS
}
