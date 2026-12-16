package fxpakpro

import (
	"context"
	"github.com/alttpo/snes-devices/devices"
	"github.com/alttpo/snes-devices/protos/sni"
	"testing"
)

func TestDevice_listFiles(t *testing.T) {
	d := openExactDevice(t)
	defer d.Close()

	type args struct {
		path string
	}
	tests := []struct {
		name      string
		args      args
		wantFiles []devices.DirEntry
		wantErr   bool
	}{
		{
			name: "list /",
			args: args{
				path: "/",
			},
			wantErr: false,
		},
		{
			name: "list ''",
			args: args{
				path: "",
			},
			wantErr: false,
		},
		{
			name: "list 'o2'",
			args: args{
				path: "o2",
			},
			wantErr: false,
		},
		{
			name: "list 'romloader'",
			args: args{
				path: "romloader",
			},
			wantErr: false,
		},
		{
			name: "list 'o2'",
			args: args{
				path: "o2",
			},
			wantErr: false,
		},
		{
			name: "list ''",
			args: args{
				path: "",
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotFiles, err := d.listFiles(context.Background(), tt.args.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("listFiles() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			for _, f := range gotFiles {
				if d.ext.lsFlags != lsFlagsAll {
					t.Logf("%v %q", f.Type, f.Name)
					continue
				}
				// firmware v1.12.0 and later: every entry has the file info
				if f.Size == nil || f.FatDate == nil || f.FatTime == nil || f.FatAttributes == nil {
					t.Fatalf("%q: file info missing: %+v", f.Name, f)
				}
				if (*f.FatAttributes&0x10 != 0) != (f.Type == sni.DirEntryType_Directory) {
					t.Errorf("%q: type %v but attributes $%02x", f.Name, f.Type, *f.FatAttributes)
				}
				t.Logf("%v %q size %d date %04x time %04x attr $%02x",
					f.Type, f.Name, *f.Size, *f.FatDate, *f.FatTime, *f.FatAttributes)
			}
		})
	}
}
