package upstream

import (
	"errors"
	"testing"
)

func TestIsCheckinInactive(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "upstream inactive message",
			err:  &Error{Kind: ErrClient, Status: 200, Msg: "code=10001 msg=签到活动未开启或已过期"},
			want: true,
		},
		{
			name: "upstream ended message",
			err:  &Error{Kind: ErrClient, Status: 200, Msg: "活动已结束"},
			want: true,
		},
		{
			name: "already checked in is not inactive",
			err:  &Error{Kind: ErrClient, Status: 200, Msg: "code=10001 msg=今天已签到"},
			want: false,
		},
		{
			name: "non-upstream error ignored",
			err:  errors.New("签到活动未开启或已过期"),
			want: false,
		},
	}
	for _, tc := range cases {
		if got := IsCheckinInactive(tc.err); got != tc.want {
			t.Errorf("%s: IsCheckinInactive = %v, want %v", tc.name, got, tc.want)
		}
	}
}
