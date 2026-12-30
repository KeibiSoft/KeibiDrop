// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (c) 2026 KeibiSoft S.R.L.
// ABOUTME: The rtc and stun config keys reach the WebRTC lane: rtc = false turns the leg
// ABOUTME: off beside KD_RTC=0, and the stun field counts when KD_STUN is unset.

package common

import (
	"net/url"
	"testing"
	"time"

	"github.com/KeibiSoft/KeibiDrop/pkg/session"
	"github.com/KeibiSoft/KeibiDrop/pkg/transport/rtc"
	"github.com/stretchr/testify/require"
)

func rtcConfigTestKD(t *testing.T) *KeibiDrop {
	t.Helper()
	u, err := url.Parse("https://relay.invalid")
	require.NoError(t, err)
	kd := newBareKD()
	kd.RelayEndoint = u
	kd.session = &session.Session{}
	return kd
}

func TestRTCEnabled_ConfigSwitchBesideTheVariable(t *testing.T) {
	if !rtc.Available {
		t.Skip("no WebRTC in this build")
	}
	kd := rtcConfigTestKD(t)
	t.Setenv("KD_RTC", "")
	require.True(t, kd.rtcEnabled(), "on by default")
	kd.RTCOff = true
	require.False(t, kd.rtcEnabled(), "rtc = false in the config file turns the leg off")
	kd.RTCOff = false
	t.Setenv("KD_RTC", "0")
	require.False(t, kd.rtcEnabled(), "KD_RTC=0 still does")
}

func TestRTCConfig_STUNFromTheConfigField(t *testing.T) {
	kd := rtcConfigTestKD(t)
	t.Setenv("KD_STUN", "")
	t.Setenv("KD_RTC_IFACES", "")
	require.Equal(t, []string{rtc.DefaultSTUN}, kd.rtcConfig(time.Second).STUN, "the build's default")
	kd.STUN = "off"
	require.Nil(t, kd.rtcConfig(time.Second).STUN, "stun = \"off\" in the config file")
	kd.STUN = "stun:a.example:3478, stun:b.example:3478"
	require.Equal(t, []string{"stun:a.example:3478", "stun:b.example:3478"}, kd.rtcConfig(time.Second).STUN)
	t.Setenv("KD_STUN", "off")
	require.Nil(t, kd.rtcConfig(time.Second).STUN, "the variable wins over the field")
}
