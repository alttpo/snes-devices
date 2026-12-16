package fxpakpro

// The fxpaktcp driver: emulators that serve the FXPAK USB command protocol,
// with its extensions, on TCP as an FXPAK does on its USB serial port. The
// protocol and the device logic are the fxpakpro driver's; only the port
// differs. A device's URI is fxpaktcp://HOST:PORT.
//
// The emulator serves one connection at a time and leaves others waiting
// unread, the way only one program can open a serial port. A probe that finds
// it busy therefore does not disturb the client that has it.

import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/alttpo/snes-devices/config"
	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
)

const tcpDriverName = "fxpaktcp"

// defaultTCPHosts is used when fxpaktcp_hosts is not set. Set it to "" to look
// for no devices.
const defaultTCPHosts = "127.0.0.1:24940"

// TCPDriver is the fxpaktcp driver.
type TCPDriver struct {
	container devices.DeviceContainer
	hosts     []string
}

func (d *TCPDriver) DisplayOrder() int   { return 1 }
func (d *TCPDriver) DisplayName() string { return "FX Pak protocol over TCP" }
func (d *TCPDriver) Kind() string        { return tcpDriverName }
func (d *TCPDriver) DisplayDescription() string {
	return "Connect to an emulator that serves the FX Pak Pro USB protocol over TCP"
}

func (d *TCPDriver) HasCapabilities(capabilities ...sni.DeviceCapability) (bool, error) {
	return devices.CheckCapabilities(capabilities, driverCapabilities)
}

func (d *TCPDriver) DeviceKey(uri *url.URL) string { return uri.Host }

func (d *TCPDriver) Device(uri *url.URL) devices.AutoCloseableDevice {
	return devices.NewAutoCloseableDevice(d.container, uri, d.DeviceKey(uri))
}

func (d *TCPDriver) DisconnectAll() {
	for _, deviceKey := range d.container.AllDeviceKeys() {
		device, ok := d.container.GetDevice(deviceKey)
		if ok {
			log.Printf("%s: disconnecting device '%s'\n", tcpDriverName, deviceKey)
			_ = device.Close()
			d.container.DeleteDevice(deviceKey)
		}
	}
}

func (d *TCPDriver) Detect() (devs []devices.DeviceDescriptor, err error) {
	for _, host := range d.hosts {
		uri := url.URL{Scheme: tcpDriverName, Host: host}
		if _, open := d.container.GetDevice(d.DeviceKey(&uri)); !open {
			if !probeTCP(host) {
				continue
			}
		}
		var e extInfo
		v, known := knownExt.Load("tcp:" + host)
		if known {
			e = v.(extInfo)
		}
		devs = append(devs, devices.DeviceDescriptor{
			Uri:                 uri,
			DisplayName:         fmt.Sprintf("%s (TCP)", host),
			Kind:                d.Kind(),
			Capabilities:        capabilitiesFor(e, known),
			DefaultAddressSpace: defaultAddressSpace,
			System:              "snes",
		})
	}
	return devs, nil
}

// probeTCP reports whether a device answers at host. When it is free, an INFO
// tells its extensions; when another client has it, the connection waits
// unread, which tells only that it is there.
func probeTCP(host string) bool {
	c, err := net.DialTimeout("tcp", host, 200*time.Millisecond)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(300 * time.Millisecond))
	// INFO+EXT: older firmware sends a plain INFO, which parseExtInfo reads as none
	cmd := newExtInfoCommand()
	if _, err = c.Write(cmd); err != nil {
		return true
	}
	rsp := make([]byte, 512)
	n := 0
	for n < len(rsp) {
		m, err := c.Read(rsp[n:])
		n += m
		if err != nil {
			return true
		}
	}
	if string(rsp[:4]) == "USBA" && rsp[4] == byte(OpRESPONSE) && binary.BigEndian.Uint32(rsp[256:260]) != 0 {
		e := parseExtInfo(rsp)
		// the version string is at 260 in both replies
		e.lsFlags = lsFlagsForVersion(string(rsp[260 : 260+clen(rsp[260:324])]))
		knownExt.Store("tcp:"+host, e)
	}
	return true
}

func (d *TCPDriver) openDevice(uri *url.URL) (devices.Device, error) {
	if uri.Host == "" {
		return nil, fmt.Errorf("%s: no host in %q", tcpDriverName, uri.String())
	}
	dev, err := openTCPDevice(uri.Host)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", tcpDriverName, err)
	}
	return dev, nil
}

// NewTCPDriver returns an fxpaktcp driver that looks for devices at hosts.
func NewTCPDriver(hosts []string) *TCPDriver {
	d := &TCPDriver{hosts: hosts}
	d.container = devices.NewDeviceDriverContainer(d.openDevice)
	return d
}

// TCPDriverInit registers the fxpaktcp driver, unless fxpaktcp_disable is
// set. It looks for devices at the comma-separated host:port list
// fxpaktcp_hosts. The fxpakpro timeouts apply.
func TCPDriverInit() {
	c := config.Get()
	if c.GetBool("fxpaktcp_disable") {
		log.Printf("Disabling %s snes driver\n", tcpDriverName)
		return
	}
	loadTimeoutConfig()
	h := defaultTCPHosts
	if c.IsSet("fxpaktcp_hosts") {
		h = c.GetString("fxpaktcp_hosts")
	}
	var hosts []string
	for _, host := range strings.Split(h, ",") {
		if host = strings.TrimSpace(host); host != "" {
			hosts = append(hosts, host)
		}
	}
	log.Printf("Enabling %s snes driver; hosts %v\n", tcpDriverName, hosts)
	devices.Register(tcpDriverName, NewTCPDriver(hosts))
}
