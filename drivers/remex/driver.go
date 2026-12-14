// Package remex is the driver for emulators with built-in Remex support, such
// as snes9x-remex, which serve the Remex protocol on TCP as an emulated FX Pak
// Pro would on its USB serial port. It speaks only Remex; see package
// github.com/alttpo/snes-devices/remex for the protocol and the device logic
// it shares with the fxpakpro driver.
//
// A device's URI is remex://HOST:PORT.
package remex

import (
	"fmt"
	"log"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/alttpo/snes-devices/config"
	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	rx "github.com/alttpo/snes-devices/remex"
)

const driverName = "remex"

var driver *Driver

// defaultHosts is used when remex_hosts is not set: snes9x-remex serves Remex
// there by default. Set remex_hosts to "" to look for no devices.
const defaultHosts = "127.0.0.1:24940"

// hosts lists the TCP addresses to look for devices at (remex_hosts).
var hosts []string

// Timeouts (remex_read_timeout, remex_write_timeout and
// remex_honor_caller_deadline).
var timeouts = rx.DefaultTimeouts

var debugLog *log.Logger

const defaultAddressSpace = sni.AddressSpace_FxPakPro

type Driver struct {
	container devices.DeviceContainer
}

func (d *Driver) DisplayOrder() int { return 1 }

func (d *Driver) DisplayName() string { return "Remex" }

func (d *Driver) DisplayDescription() string {
	return "Connect to an emulator with built-in Remex support over TCP"
}

func (d *Driver) Kind() string { return driverName }

// baseCapabilities are what a device supports before its hello features are
// known: it speaks only Remex.
var baseCapabilities = []sni.DeviceCapability{
	sni.DeviceCapability_ReadMemory,
	sni.DeviceCapability_WriteMemory,
	sni.DeviceCapability_ExecuteASM,
	sni.DeviceCapability_FetchFields,
	sni.DeviceCapability_Remex,
}

// fsCapabilities are added for a device that serves the filesystem opcodes
// (hello features bit 0).
var fsCapabilities = []sni.DeviceCapability{
	sni.DeviceCapability_ReadDirectory,
	sni.DeviceCapability_MakeDirectory,
	sni.DeviceCapability_RemoveFile,
	sni.DeviceCapability_RenameFile,
	sni.DeviceCapability_PutFile,
	sni.DeviceCapability_GetFile,
	sni.DeviceCapability_RemexFilesystem,
}

// capabilitiesFor are the capabilities of a device whose hello has the given
// features: the filesystem, and console control (section 15).
func capabilitiesFor(features uint32) []sni.DeviceCapability {
	caps := append([]sni.DeviceCapability(nil), baseCapabilities...)
	if features&rx.FeatureFilesystem != 0 {
		caps = append(caps, fsCapabilities...)
	}
	if features&rx.FeatureReset != 0 {
		caps = append(caps, sni.DeviceCapability_ResetSystem)
	}
	if features&rx.FeatureMenuReset != 0 {
		caps = append(caps, sni.DeviceCapability_ResetToMenu)
	}
	if features&rx.FeatureBoot != 0 {
		caps = append(caps, sni.DeviceCapability_BootFile)
	}
	return caps
}

// allCapabilities is everything a device may support.
var allCapabilities = capabilitiesFor(^uint32(0))

func (d *Driver) HasCapabilities(capabilities ...sni.DeviceCapability) (bool, error) {
	return devices.CheckCapabilities(capabilities, allCapabilities)
}

// features remembers the hello features of each host, from a probe or a
// session.
var features sync.Map

func (d *Driver) Detect() (devs []devices.DeviceDescriptor, err error) {
	for _, host := range hosts {
		uri := url.URL{Scheme: driverName, Host: host}
		if _, open := d.container.GetDevice(d.DeviceKey(&uri)); !open {
			// The emulator holds a connection that closes again unread
			// without effect, so this does not disturb a session.
			if !probe(host) {
				continue
			}
		}
		caps := baseCapabilities
		if f, ok := features.Load(host); ok {
			caps = capabilitiesFor(f.(uint32))
		}
		devs = append(devs, devices.DeviceDescriptor{
			Uri:                 uri,
			DisplayName:         fmt.Sprintf("Remex at %s", host),
			Kind:                d.Kind(),
			Capabilities:        caps,
			DefaultAddressSpace: defaultAddressSpace,
			System:              "snes",
		})
	}
	return devs, nil
}

// probe reports whether a device answers at host. When it is free, it enters
// Remex long enough to read the hello, and remembers the device's features;
// when another host has it open, the connection waits unread, which tells
// only that the device is there.
func probe(host string) bool {
	c, err := net.DialTimeout("tcp", host, 200*time.Millisecond)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(300 * time.Millisecond))
	if h, ok := rx.Probe(c); ok {
		features.Store(host, h.Features)
	}
	return true
}

func (d *Driver) DeviceKey(uri *url.URL) string { return uri.Host }

func (d *Driver) Device(uri *url.URL) devices.AutoCloseableDevice {
	return devices.NewAutoCloseableDevice(d.container, uri, d.DeviceKey(uri))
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

func (d *Driver) openDevice(uri *url.URL) (devices.Device, error) {
	if uri.Host == "" {
		return nil, fmt.Errorf("%s: no host in %q", driverName, uri.String())
	}
	p, err := openTCPPort(uri.Host)
	if err != nil {
		return nil, err
	}
	dev := newDevice(p, uri.Host)
	if err = dev.Init(); err != nil {
		_ = dev.Close()
		return nil, err
	}
	return dev, nil
}

func newDriver() *Driver {
	d := &Driver{}
	d.container = devices.NewDeviceDriverContainer(d.openDevice)
	return d
}

func DriverInit() {
	if config.Get().GetBool("remex_disable") {
		log.Printf("Disabling remex snes driver\n")
		return
	}

	if config.Get().GetBool("debug") {
		defaultLogger := log.Default()
		debugLog = log.New(defaultLogger.Writer(), "remex: ", defaultLogger.Flags()|log.Lmsgprefix)
	}

	loadConfig()

	log.Println("Enabling remex snes driver")

	driver = newDriver()
	devices.Register(driverName, driver)
}

// loadConfig applies the driver's settings from configuration. Each is only
// overridden when actually configured, so the defaults apply when the driver
// is initialized without a loaded config, as the tests do.
func loadConfig() {
	c := config.Get()
	if c.IsSet("remex_read_timeout") {
		if v := c.GetDuration("remex_read_timeout"); v > 0 {
			timeouts.NoData = v
		} else {
			log.Printf("%s: ignoring non-positive remex_read_timeout %q\n", driverName, c.GetString("remex_read_timeout"))
		}
	}
	if c.IsSet("remex_write_timeout") {
		if v := c.GetDuration("remex_write_timeout"); v > 0 {
			timeouts.Write = v
		} else {
			log.Printf("%s: ignoring non-positive remex_write_timeout %q\n", driverName, c.GetString("remex_write_timeout"))
		}
	}
	if c.IsSet("remex_honor_caller_deadline") {
		timeouts.HonorCallerDeadline = c.GetBool("remex_honor_caller_deadline")
	}

	h := defaultHosts
	if c.IsSet("remex_hosts") {
		h = c.GetString("remex_hosts")
	}
	hosts = nil
	for _, host := range strings.Split(h, ",") {
		if host = strings.TrimSpace(host); host != "" {
			hosts = append(hosts, host)
		}
	}

	log.Printf("%s: hosts: %v; read timeout %v, write timeout %v, honor caller deadline %v\n",
		driverName, hosts, timeouts.NoData, timeouts.Write, timeouts.HonorCallerDeadline)
}
