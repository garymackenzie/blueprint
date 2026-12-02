package fwinv

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Getter reads a Redfish resource by path into v (redfish.Client).
type Getter interface {
	Get(ctx context.Context, ref string, v any) error
}

// MaxMembers bounds the firmware inventory read (a large server has ~60).
const MaxMembers = 256

type link struct {
	ID string `json:"@odata.id"`
}

type collection struct {
	Members []json.RawMessage `json:"Members"`
}

type serviceRoot struct {
	Vendor                    string                     `json:"Vendor"`
	RedfishVersion            string                     `json:"RedfishVersion"`
	Oem                       map[string]json.RawMessage `json:"Oem"`
	Systems                   link                       `json:"Systems"`
	Managers                  link                       `json:"Managers"`
	UpdateService             link                       `json:"UpdateService"`
	ProtocolFeaturesSupported struct {
		ExpandQuery struct {
			ExpandAll bool `json:"ExpandAll"`
			Levels    bool `json:"Levels"`
			NoLinks   bool `json:"NoLinks"`
		} `json:"ExpandQuery"`
	} `json:"ProtocolFeaturesSupported"`
}

type computerSystem struct {
	ID           string `json:"Id"`
	Manufacturer string `json:"Manufacturer"`
	Model        string `json:"Model"`
	UUID         string `json:"UUID"`
	BiosVersion  string `json:"BiosVersion"`
	Bios         link   `json:"Bios"`
	SecureBoot   link   `json:"SecureBoot"`
	Links        struct {
		ManagedBy []link `json:"ManagedBy"`
	} `json:"Links"`
}

// Collect reads the firmware inventory through g: the service root, the
// computer system that is this host (hostUUID, from SMBIOS; the first one
// if none matches), its BIOS and Secure Boot, its manager and the update
// service's firmware inventory. An error means nothing usable was read (the
// service root or system was unreachable, or credentials were refused); a
// section that fails on its own is reported as unavailable and the state as
// degraded.
func Collect(ctx context.Context, g Getter, hostUUID string) (*Report, error) {
	var root serviceRoot
	if err := g.Get(ctx, "/redfish/v1", &root); err != nil {
		return nil, fmt.Errorf("reading the service root: %w", err)
	}
	sys, err := findSystem(ctx, g, root.Systems.ID, hostUUID)
	if err != nil {
		return nil, err
	}
	d := DriverFor(root.Vendor, root.Oem)
	r := &Report{Version: ReportVersion, Status: Status{
		State: StateAvailable, Vendor: root.Vendor, Model: sys.Model, Driver: d.Name(),
		BMC: &BMC{RedfishVersion: root.RedfishVersion},
	}}
	if r.Status.Vendor == "" {
		r.Status.Vendor = sys.Manufacturer
	}
	sections := []struct {
		name string
		read func() error
	}{
		{"bios", func() error { return readBIOS(ctx, g, d, sys, r) }},
		{"manager", func() error { return readManager(ctx, g, root, sys, r.Status.BMC) }},
		{"firmwareInventory", func() error { return readInventory(ctx, g, d, root, r) }},
	}
	for _, s := range sections {
		if err := s.read(); err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("reading the firmware inventory: %w", ctx.Err())
			}
			if r.Status.Unavailable == nil {
				r.Status.Unavailable = map[string]string{}
			}
			r.Status.Unavailable[s.name] = err.Error()
		}
	}
	if len(r.Status.Unavailable) > 0 {
		names := make([]string, 0, len(r.Status.Unavailable))
		for k := range r.Status.Unavailable {
			names = append(names, k)
		}
		sort.Strings(names)
		r.Status.State, r.Status.Reason = StateDegraded, ReasonBMCError
		r.Status.Message = "couldn't read " + strings.Join(names, ", ")
	}
	r.Status.ComponentCount = len(r.Components)
	return r, nil
}

func findSystem(ctx context.Context, g Getter, ref, hostUUID string) (*computerSystem, error) {
	if ref == "" {
		return nil, fmt.Errorf("the service root has no Systems")
	}
	var c collection
	if err := g.Get(ctx, ref, &c); err != nil {
		return nil, fmt.Errorf("reading systems: %w", err)
	}
	var first *computerSystem
	for _, m := range c.Members {
		var l link
		if json.Unmarshal(m, &l) != nil || l.ID == "" {
			continue
		}
		var s computerSystem
		if err := g.Get(ctx, l.ID, &s); err != nil {
			return nil, fmt.Errorf("reading system: %w", err)
		}
		if hostUUID != "" && strings.EqualFold(s.UUID, hostUUID) {
			return &s, nil
		}
		if first == nil {
			first = &s
		}
	}
	if first == nil {
		return nil, fmt.Errorf("the BMC lists no computer system")
	}
	return first, nil
}

func readBIOS(ctx context.Context, g Getter, d FirmwareDriver, sys *computerSystem, r *Report) error {
	b := &BIOS{BIOSVersion: sys.BiosVersion}
	r.BIOS = b
	var errs []string
	if sys.SecureBoot.ID != "" {
		var sb struct {
			Enable      *bool  `json:"SecureBootEnable"`
			CurrentBoot string `json:"SecureBootCurrentBoot"`
			Mode        string `json:"SecureBootMode"`
		}
		if err := g.Get(ctx, sys.SecureBoot.ID, &sb); err != nil {
			errs = append(errs, err.Error())
		} else {
			b.SecureBoot = &SecureBoot{Enabled: sb.Enable, CurrentBoot: sb.CurrentBoot, Mode: sb.Mode}
		}
	}
	if sys.Bios.ID != "" {
		var cur struct {
			Attributes map[string]json.RawMessage `json:"Attributes"`
			Settings   struct {
				Object link `json:"SettingsObject"`
			} `json:"@Redfish.Settings"`
		}
		if err := g.Get(ctx, sys.Bios.ID, &cur); err != nil {
			errs = append(errs, err.Error())
		} else {
			b.Attributes = Allowed(d, cur.Attributes)
			if obj := cur.Settings.Object.ID; obj != "" && obj != sys.Bios.ID {
				var pending struct {
					Attributes map[string]json.RawMessage `json:"Attributes"`
				}
				if err := g.Get(ctx, obj, &pending); err != nil {
					errs = append(errs, err.Error())
				} else {
					b.PendingChanges, b.PendingAttributes = Pending(d, cur.Attributes, pending.Attributes)
				}
			}
		}
	}
	d.Normalize(b)
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func readManager(ctx context.Context, g Getter, root serviceRoot, sys *computerSystem, bmc *BMC) error {
	ref := ""
	if len(sys.Links.ManagedBy) > 0 {
		ref = sys.Links.ManagedBy[0].ID
	} else if root.Managers.ID != "" {
		var c collection
		if err := g.Get(ctx, root.Managers.ID, &c); err != nil {
			return err
		}
		if len(c.Members) > 0 {
			var l link
			_ = json.Unmarshal(c.Members[0], &l)
			ref = l.ID
		}
	}
	if ref == "" {
		return fmt.Errorf("no manager found")
	}
	var m struct {
		Name            string `json:"Name"`
		Model           string `json:"Model"`
		FirmwareVersion string `json:"FirmwareVersion"`
	}
	if err := g.Get(ctx, ref, &m); err != nil {
		return err
	}
	bmc.Model, bmc.FirmwareVersion = m.Model, m.FirmwareVersion
	if bmc.Model == "" {
		bmc.Model = m.Name
	}
	return nil
}

func readInventory(ctx context.Context, g Getter, d FirmwareDriver, root serviceRoot, r *Report) error {
	if root.UpdateService.ID == "" {
		return fmt.Errorf("the service root has no UpdateService")
	}
	var us struct {
		FirmwareInventory link `json:"FirmwareInventory"`
	}
	if err := g.Get(ctx, root.UpdateService.ID, &us); err != nil {
		return err
	}
	ref := us.FirmwareInventory.ID
	if ref == "" {
		return fmt.Errorf("the update service has no FirmwareInventory")
	}
	var c collection
	eq := root.ProtocolFeaturesSupported.ExpandQuery
	expanded := false
	if eq.NoLinks || eq.ExpandAll {
		q := "?$expand=."
		if eq.Levels {
			q = "?$expand=.($levels=1)"
		}
		expanded = g.Get(ctx, ref+q, &c) == nil // some BMCs advertise $expand and then fail it
	}
	if !expanded {
		if err := g.Get(ctx, ref, &c); err != nil {
			return err
		}
	}
	if len(c.Members) > MaxMembers {
		c.Members = c.Members[:MaxMembers]
	}
	members := make([]Member, 0, len(c.Members))
	failed, lastErr := 0, error(nil)
	for _, raw := range c.Members {
		var m Member
		if err := json.Unmarshal(raw, &m); err != nil {
			failed, lastErr = failed+1, err
			continue
		}
		if m.ID == "" && m.ODataID != "" { // a reference, not expanded
			if err := g.Get(ctx, m.ODataID, &m); err != nil {
				failed, lastErr = failed+1, err
				continue
			}
		}
		members = append(members, m)
	}
	r.Components = Components(d, members)
	if failed > 0 {
		return fmt.Errorf("%d of %d members unreadable: %w", failed, len(c.Members), lastErr)
	}
	return nil
}
