package main

import (
	"reflect"
	"testing"
	"time"
)

func TestParseQDCUSBCfgAndToggleADB(t *testing.T) {
	config, err := parseQDCUSBCfg("AT+QCFG=\"usbcfg\"\r\n+QCFG: \"usbcfg\",0x2C7C,0x125,1,1,1,1,1,0,1\r\nOK")
	if err != nil {
		t.Fatal(err)
	}
	if config.VendorID != 0x2c7c || config.ProductID != 0x0125 {
		t.Fatalf("ids=%04x:%04x", config.VendorID, config.ProductID)
	}
	want := []int{1, 1, 1, 1, 1, 0, 1}
	if !reflect.DeepEqual(config.Functions, want) {
		t.Fatalf("functions=%v", config.Functions)
	}
	config.Functions[5] = 1
	if command := config.Command(); command != `AT+QCFG="usbcfg",0x2C7C,0x0125,1,1,1,1,1,1,1` {
		t.Fatalf("command=%q", command)
	}
	if err := config.Validate(); err != nil {
		t.Fatalf("Validate()=%v", err)
	}
	config.VendorID = 0xffff
	if err := config.Validate(); err == nil {
		t.Fatal("accepted unsupported USB identity")
	}
}

func TestParseADBDevicesAcceptsOnlyReadyDevices(t *testing.T) {
	input := "List of devices attached\nserial-a device usb:1\nserial-b unauthorized usb:2\n\n"
	if got := parseADBDevices(input); !reflect.DeepEqual(got, []string{"serial-a"}) {
		t.Fatalf("devices=%v", got)
	}
}

func TestParseADBFreshBootProbe(t *testing.T) {
	uid, uptime, err := parseADBFreshBootProbe("0\r\n18.75 7.25\r\n")
	if err != nil {
		t.Fatal(err)
	}
	if uid != "0" || uptime != 18_750*time.Millisecond {
		t.Fatalf("uid=%q uptime=%s", uid, uptime)
	}
	for _, input := range []string{"", "0\nnot-a-number 1.0", "0\n-1.0 1.0"} {
		if _, _, err := parseADBFreshBootProbe(input); err == nil {
			t.Fatalf("accepted invalid probe %q", input)
		}
	}
}

func TestRuntimeObservesADBFlagFromUSBConfig(t *testing.T) {
	runtime := &qdcVoiceRuntime{status: qdcVoiceRuntimeStatus{}}
	runtime.ObserveUSBCfg(`+QCFG: "usbcfg",0x2C7C,0x125,1,1,1,1,1,1,1`)
	if !runtime.Status().ADBEnabled {
		t.Fatal("ADB flag was not observed")
	}
	runtime.ObserveUSBCfg(`+QCFG: "usbcfg",0x2C7C,0x125,1,1,1,1,1,0,1`)
	if runtime.Status().ADBEnabled {
		t.Fatal("ADB flag remained enabled after observing restored config")
	}
}

func TestRuntimeManifestHasUniqueArtifactsAndDeployPayload(t *testing.T) {
	seen := map[string]bool{}
	deploy := 0
	for _, artifact := range qdcRuntimeArtifacts {
		if artifact.Name == "" || artifact.Size <= 0 || len(artifact.SHA256) != 64 {
			t.Fatalf("invalid artifact: %#v", artifact)
		}
		if seen[artifact.Name] {
			t.Fatalf("duplicate artifact: %s", artifact.Name)
		}
		seen[artifact.Name] = true
		if artifact.Deploy {
			deploy++
		}
	}
	if deploy != 3 {
		t.Fatalf("deploy artifacts=%d, want 3", deploy)
	}
}
