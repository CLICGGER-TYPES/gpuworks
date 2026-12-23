package messages

import "testing"

func TestLeaderChangeFallbackAndNotice(t *testing.T) {
	c := LeaderChange{From: "192.0.2.1", To: "192.0.2.2", StallMS: 2400, ElectionTimeoutMS: 1500, SilentMS: 1630, AvailableBytes: 50, RequiredBytes: 144}
	for _, tc := range []struct {
		code, stall, want string
		notice            bool
	}{
		{ErrorClusterLeadershipHandedOver, "", "Member 192.0.2.1 stopped normally, so leadership moved to 192.0.2.2.", false},
		{LeaderChangeOnRequest, "", "Leadership was handed from 192.0.2.1 to 192.0.2.2 for an upgrade or a membership change.", false},
		{ErrorClusterLeadershipHandedOverAfterStall, LeaderStallLogWrite, "On member 192.0.2.1 the disk stalled for 2400 ms (limit 1500 ms), so leadership moved to 192.0.2.2.", true},
		{ErrorClusterLeadershipHandedOverAfterStall, LeaderStallLoopLate, "On member 192.0.2.1 the database did not respond for 2400 ms (limit 1500 ms), so leadership moved to 192.0.2.2.", true},
		{ErrorClusterLeadershipHandedOverAfterStall, LeaderStallProcess, "On member 192.0.2.1 the server process got no CPU for 2400 ms (limit 1500 ms), so leadership moved to 192.0.2.2.", true},
		{ErrorClusterLeadershipHandedOverForStorage, "", "The data disk of member 192.0.2.1 is nearly full (50 bytes free, 144 needed), so leadership moved to 192.0.2.2.", true},
		{LeaderChangeSilentLeader, "", "Member 192.0.2.2 heard nothing from the leader 192.0.2.1 for 1630 ms (limit 1500 ms) and took over.", true},
		{LeaderChangeRegained, "", "Member 192.0.2.2 lost the leadership for a moment and took it back; the reason is in its log.", true},
		{LeaderChangeUnknown, "", "Leadership moved from 192.0.2.1 to 192.0.2.2; the reason is not known. See the log of 192.0.2.1.", true},
	} {
		c.Code, c.Stall = tc.code, tc.stall
		if got := c.Fallback(); got != tc.want || c.Notice() != tc.notice {
			t.Errorf("%s %s: %q notice=%v, want %q notice=%v", tc.code, tc.stall, got, c.Notice(), tc.want, tc.notice)
		}
	}
	c.Code, c.From = LeaderChangeUnknown, ""
	if got, want := c.Fallback(), "Leadership moved to 192.0.2.2; the reason is not known. See the previous leader's log."; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	if _, ok := c.Params()["from"]; ok {
		t.Error("params name a leader nobody knows")
	}
}
