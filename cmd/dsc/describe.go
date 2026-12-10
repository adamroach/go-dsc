package main

import (
	"strings"

	dscv1 "github.com/adamroach/go-dsc/api/dsc/v1"
)

// describe phrases an activity entry for people, as the dashboard does.
func describe(a *dscv1.Activity) string {
	z := a.GetZoneName()
	p := a.GetPartitionName()
	by := ""
	if a.GetUserName() != "" {
		by = " by " + a.GetUserName()
	}
	switch a.GetEvent() {
	case "zone_open":
		return z + " opened"
	case "zone_restored":
		return z + " closed"
	case "zone_alarm":
		return "ALARM: " + z + " (" + p + ")"
	case "zone_alarm_restore":
		return z + " alarm cleared"
	case "zone_tamper":
		return z + " tampered"
	case "zone_tamper_restore":
		return z + " tamper cleared"
	case "zone_fault":
		return z + " fault"
	case "zone_fault_restore":
		return z + " fault cleared"
	case "partition_armed":
		return p + " armed " + strings.ReplaceAll(a.GetFields()["Mode"], "-", " ")
	case "partition_disarmed":
		return p + " disarmed"
	case "partition_ready":
		return p + " ready"
	case "partition_not_ready":
		return p + " not ready"
	case "partition_in_alarm":
		return "ALARM: " + p
	case "exit_delay_in_progress":
		return p + " exit delay started"
	case "entry_delay_in_progress":
		return p + " entry delay started"
	case "user_closing":
		return p + " armed" + by
	case "user_opening":
		return p + " disarmed" + by
	case "invalid_access_code":
		return "Invalid access code on " + p
	case "link_up":
		return "IT-100 connected"
	case "link_down":
		if e := a.GetFields()["Error"]; e != "" {
			return "IT-100 disconnected (" + e + ")"
		}
		return "IT-100 disconnected"
	}
	if subject := z + p; subject != "" {
		if z != "" {
			subject = z
		} else {
			subject = p
		}
		return a.GetTitle() + ": " + subject
	}
	return a.GetTitle()
}
