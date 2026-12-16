package fxpakpro

import (
	"errors"
	"fmt"
	"github.com/alttpo/snes-devices/config"
	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"log"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.bug.st/serial"
	"go.bug.st/serial/enumerator"
)

const (
	driverName = "fxpakpro"
)

var driver *Driver

var baudRates = []int{
	921600, // first rate that works on Windows
	460800,
	256000,
	230400, // first rate that works on MacOS
	153600,
	128000,
	115200,
	76800,
	57600,
	38400,
	28800,
	19200,
	14400,
	9600,
}

const defaultAddressSpace = sni.AddressSpace_FxPakPro

type Driver struct {
	container devices.DeviceContainer
	enumLock  sync.Mutex
}

func (d *Driver) DisplayOrder() int {
	return 0
}

func (d *Driver) DisplayName() string {
	return "FX Pak Pro"
}

func (d *Driver) DisplayDescription() string {
	return "Connect to an FX Pak Pro or SD2SNES via USB"
}

func (d *Driver) Kind() string { return "fxpakpro" }

var driverCapabilities = []sni.DeviceCapability{
	sni.DeviceCapability_ReadMemory,
	sni.DeviceCapability_WriteMemory,
	sni.DeviceCapability_ResetSystem,
	sni.DeviceCapability_ResetToMenu,
	sni.DeviceCapability_ExecuteASM,
	sni.DeviceCapability_FetchFields,
	// filesystem:
	sni.DeviceCapability_ReadDirectory,
	sni.DeviceCapability_MakeDirectory,
	sni.DeviceCapability_RemoveFile,
	sni.DeviceCapability_RenameFile,
	sni.DeviceCapability_PutFile,
	sni.DeviceCapability_GetFile,
	sni.DeviceCapability_BootFile,
	// with firmware that has the USB protocol extensions (extCapsFor):
	sni.DeviceCapability_WatchMemory,
	sni.DeviceCapability_SRAMControl,
	sni.DeviceCapability_StatFile,
	sni.DeviceCapability_StatFileFreeSpace,
	sni.DeviceCapability_MoveFile,
	sni.DeviceCapability_SetFileInfo,
	sni.DeviceCapability_TruncateFile,
	sni.DeviceCapability_FileCRC32,
	sni.DeviceCapability_FileCRC32Length,
	sni.DeviceCapability_FileCRC32Key,
	sni.DeviceCapability_ReadFile,
	sni.DeviceCapability_ReadFileLength,
	sni.DeviceCapability_WriteFile,
	// with firmware v1.12.0 and later (lsFlagsFor):
	sni.DeviceCapability_ReadDirectoryFileSize,
	sni.DeviceCapability_ReadDirectoryFileDate,
	sni.DeviceCapability_ReadDirectoryFileTime,
	sni.DeviceCapability_ReadDirectoryFileAttributes,
}

// capabilitiesFor returns the capabilities of a port whose firmware has the
// extensions in e (and LS flags e.lsFlags). A port that has not been opened
// yet is assumed to have them all.
func capabilitiesFor(e extInfo, known bool) (caps []sni.DeviceCapability) {
	for _, c := range driverCapabilities {
		if need, ok := extCapsFor[c]; ok && known && !e.has(need) {
			continue
		}
		if need, ok := lsFlagsFor[c]; ok && known && e.lsFlags&need != need {
			continue
		}
		caps = append(caps, c)
	}
	return
}

func (d *Driver) HasCapabilities(capabilities ...sni.DeviceCapability) (bool, error) {
	return devices.CheckCapabilities(capabilities, driverCapabilities)
}

func (d *Driver) DisconnectAll() {
	for _, deviceKey := range d.container.AllDeviceKeys() {
		device, ok := d.container.GetDevice(deviceKey)
		if ok {
			log.Printf("%s: disconnecting device '%s'\n", driverName, deviceKey)
			_ = device.Close()
			d.container.DeleteDevice(deviceKey)
		}
	}
}

func (d *Driver) Detect() (devs []devices.DeviceDescriptor, err error) {
	d.enumLock.Lock()
	defer d.enumLock.Unlock()

	var ports []*enumerator.PortDetails

	devs = make([]devices.DeviceDescriptor, 0, 2)

	ports, err = enumerator.GetDetailedPortsList()
	if err != nil {
		return
	}

	for _, port := range ports {
		if !port.IsUSB {
			continue
		}

		// When more than one fxpakpro is connected only one of the devices gets the SerialNumber="DEMO00000000";
		// This is likely a bug in serial library.
		if (port.SerialNumber == "DEMO00000000") || (port.VID == "1209" && port.PID == "5A22") {
			var e extInfo
			v, known := knownExt.Load(port.Name)
			if known {
				e = v.(extInfo)
			}
			devs = append(devs, devices.DeviceDescriptor{
				Uri:                 url.URL{Scheme: driverName, Host: ".", Path: port.Name},
				DisplayName:         fmt.Sprintf("%s (%s:%s)", port.Name, port.VID, port.PID),
				Kind:                d.Kind(),
				Capabilities:        capabilitiesFor(e, known),
				DefaultAddressSpace: defaultAddressSpace,
				System:              "snes",
			})
		}
	}

	err = nil
	return
}

func (d *Driver) openPort(portName string, baudRequest int) (f serial.Port, err error) {
	f = serial.Port(nil)

	// Try all the common baud rates in descending order:
	var baud int
	for _, baud = range baudRates {
		if baud > baudRequest {
			continue
		}

		log.Printf("%s: open(name=\"%s\", baud=%d)\n", driverName, portName, baud)
		f, err = openPortRetryBusy(portName, baud)
		if err == nil {
			break
		}
		log.Printf("%s: open(name=\"%s\"): %v\n", driverName, portName, err)

		// Only walk down to the next rate when this one specifically was
		// rejected. Any other failure -- the port is gone, busy, or wedged --
		// applies equally to every rate, and retrying all of them just delays
		// the error. A wedged fxpakpro makes each open attempt block for tens of
		// seconds on Windows, so retrying the whole table costs minutes during
		// which the caller is stuck.
		var portErr *serial.PortError
		if !errors.As(err, &portErr) || portErr.Code() != serial.InvalidSpeed {
			return nil, fmt.Errorf(
				"%s: failed to open serial port %s at baud %d: %w",
				driverName, portName, baud, err)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("%s: failed to open serial port at any baud rate: %w", driverName, err)
	}

	// set DTR:
	// log.Printf("serial: Set DTR on\n")
	if err = f.SetDTR(true); err != nil {
		// log.Printf("serial: %v\n", err)
		_ = f.Close()
		return nil, fmt.Errorf("%s: failed to set DTR: %w", driverName, err)
	}

	// Discard anything left over from a previous session before issuing the
	// first command. The fxpakpro cannot reset its transmit state when a client
	// disconnects, so a reconnect can find bytes from an interrupted command
	// still queued. Reading those as the first response desyncs the protocol:
	// INFO comes back well-formed but with empty fields, Init() rejects it as a
	// fatal error, and autoCloseableDevice reacts to that by closing and
	// reopening -- turning one stale block into a reconnect loop.
	//
	// Failure to flush is not itself fatal; log it and let Init() decide.
	if ferr := f.ResetInputBuffer(); ferr != nil {
		log.Printf("%s: ResetInputBuffer: %v\n", driverName, ferr)
	}
	if ferr := f.ResetOutputBuffer(); ferr != nil {
		log.Printf("%s: ResetOutputBuffer: %v\n", driverName, ferr)
	}

	return
}

// openPortRetryBusy opens the port, retrying briefly while the OS reports it
// busy.
//
// After a write is abandoned the port is closed on another goroutine, because a
// synchronous close would block behind the very write we gave up on. The
// orphaned write still holds the handle until it unwinds, so a reopen attempted
// immediately afterwards fails with "Serial port busy" -- and autoCloseableDevice
// reopens as soon as the fatal error propagates, which is microseconds later.
// Observed in the field: every request after a stalled transfer failed to open
// the port even though the device itself was fine.
//
// Retry for a short while so that window closes on its own. If the device has
// genuinely stopped draining, the orphan never unwinds and this still gives up;
// no amount of retrying fixes that, but it does fix the common case where the
// close simply had not landed yet.
func openPortRetryBusy(portName string, baud int) (f serial.Port, err error) {
	const busyRetryFor = 3 * time.Second
	const busyRetryEvery = 50 * time.Millisecond

	deadline := time.Now().Add(busyRetryFor)
	for attempt := 1; ; attempt++ {
		f, err = serial.Open(portName, &serial.Mode{
			BaudRate: baud,
			DataBits: 8,
			Parity:   serial.NoParity,
			StopBits: serial.OneStopBit,
		})
		if err == nil {
			if attempt > 1 {
				log.Printf("%s: open(name=%q) succeeded on attempt %d\n",
					driverName, portName, attempt)
			}
			return
		}

		var portErr *serial.PortError
		if !errors.As(err, &portErr) || portErr.Code() != serial.PortBusy {
			return
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf(
				"%s: port %s still busy after %v; a previous transfer's write "+
					"may still be stuck: %w", driverName, portName, busyRetryFor, err)
		}
		time.Sleep(busyRetryEvery)
	}
}

func (d *Driver) DeviceKey(uri *url.URL) (key string) {
	key = uri.Path
	// macos/linux paths:
	if strings.HasPrefix(key, "/dev/") {
		key = key[len("/dev/"):]
	}
	if strings.HasPrefix(key, "cu.usbmodem") {
		key = key[len("cu.usbmodem"):]
	}
	// macos   key should look like `DEMO000000001` with the final `1` suffix being the device index if multiple are connected.
	// windows key should look like `COM4` with the port number varying
	// linux   no idea what these devices look like yet, likely `/dev/...` possibly `ttyUSB0`?
	return
}

func (d *Driver) openDevice(uri *url.URL) (device devices.Device, err error) {
	portName := uri.Path

	var baudRequest int
	if runtime.GOOS == "darwin" {
		baudRequest = baudRates[3]
	} else {
		baudRequest = baudRates[0]
	}
	if baudStr := uri.Query().Get("baud"); baudStr != "" {
		baudRequest, _ = strconv.Atoi(baudStr)
	}

	var f serial.Port
	f, err = d.openPort(portName, baudRequest)
	if err != nil {
		return
	}

	dev := &Device{f: &devicePort{Port: f}, portName: portName}

	// attempt to init the device:
	if err = dev.Init(); err != nil {
		if clerr := dev.Close(); clerr != nil {
			log.Printf("%s: failed to close device: %v\n", driverName, clerr)
		}
		dev = nil
		return
	}

	device = dev
	return
}

func (d *Driver) Device(uri *url.URL) devices.AutoCloseableDevice {
	return devices.NewAutoCloseableDevice(
		d.container,
		uri,
		d.DeviceKey(uri),
	)
}

var debugLog *log.Logger

// tracef logs one line of the command and record stream while debugging (the
// "debug" setting): which commands went out and what came back, so a stream
// that falls out of step can be traced to the exchange that caused it.
//
// The "fxpakpro_trace" setting turns on only this trace, without the debug
// setting's hex dump of every read, which slows the host enough to hide
// timing-dependent faults.
func tracef(format string, args ...any) {
	if traceLog != nil {
		traceLog.Printf("trace: "+format, args...)
	}
}

var traceLog *log.Logger

func regionsString(regions []region) string {
	var b strings.Builder
	for i, r := range regions {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "$%06X+%d", r.addr, r.size)
	}
	return b.String()
}

func DriverInit() {
	if config.Get().GetBool("fxpakpro_disable") {
		log.Printf("Disabling fxpakpro snes driver\n")
		return
	}

	if config.Get().GetBool("debug") {
		log.Println("Debug Mode Active")
		defaultLogger := log.Default()
		debugLog = log.New(
			defaultLogger.Writer(),
			"fxpakpro: ",
			defaultLogger.Flags()|log.Lmsgprefix,
		)
	}

	if debugLog != nil || config.Get().GetBool("fxpakpro_trace") {
		traceLog = log.New(log.Default().Writer(), "fxpakpro: ", log.Default().Flags()|log.Lmsgprefix)
	}

	loadTimeoutConfig()

	log.Println("Enabling fxpakpro snes driver")

	driver = &Driver{}
	driver.container = devices.NewDeviceDriverContainer(driver.openDevice)
	devices.Register(driverName, driver)
}

// loadTimeoutConfig applies the driver's timeout and cancellation settings from
// configuration. Each is only overridden when actually configured, so the
// built-in defaults in serial.go still apply when the driver is initialized
// without a loaded config -- as the tests do. viper's IsSet reports true once a
// default is registered, so this picks up the values in config.sniConfigs as
// well as anything the user set.
func loadTimeoutConfig() {
	if config.Get().IsSet("fxpakpro_read_timeout") {
		if v := config.Get().GetDuration("fxpakpro_read_timeout"); v > 0 {
			noDataTimeout = v
		} else {
			log.Printf("%s: ignoring non-positive fxpakpro_read_timeout %q\n",
				driverName, config.Get().GetString("fxpakpro_read_timeout"))
		}
	}
	if config.Get().IsSet("fxpakpro_write_timeout") {
		if v := config.Get().GetDuration("fxpakpro_write_timeout"); v > 0 {
			writeTimeout = v
		} else {
			log.Printf("%s: ignoring non-positive fxpakpro_write_timeout %q\n",
				driverName, config.Get().GetString("fxpakpro_write_timeout"))
		}
	}
	if config.Get().IsSet("fxpakpro_honor_caller_deadline") {
		honorCallerDeadline = config.Get().GetBool("fxpakpro_honor_caller_deadline")
	}
	if config.Get().IsSet("fxpakpro_chunk_delay") {
		if v := config.Get().GetDuration("fxpakpro_chunk_delay"); v >= 0 {
			chunkDelay = v
		} else {
			log.Printf("%s: ignoring negative fxpakpro_chunk_delay %q\n",
				driverName, config.Get().GetString("fxpakpro_chunk_delay"))
		}
	}

	log.Printf("%s: read timeout %v, write timeout %v, honor caller deadline %v, chunk delay %v\n",
		driverName, noDataTimeout, writeTimeout, honorCallerDeadline, chunkDelay)
}
