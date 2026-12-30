package cluster

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"pkg.akt.dev/go/testutil"

	cip "github.com/akash-network/provider/cluster/types/v1beta3/clients/ip"
	cipmocks "github.com/akash-network/provider/mocks/cluster/types/clients/ip"
)

// Test_runCheck_IPConfirmContinuesAfterError guards against a per-item IP status
// error aborting the whole confirmation pass. The error is explicitly non-fatal
// ("The other results retrieved in this code are still valid"), so a failure on
// one reservation must not stop the remaining ones from being confirmed —
// otherwise their IPs stay pending forever and the IP quota leaks.
func Test_runCheck_IPConfirmContinuesAfterError(t *testing.T) {
	mkReservation := func(t *testing.T) *reservation {
		return &reservation{
			order:            testutil.OrderID(t),
			allocated:        true,
			ipsConfirmed:     false,
			endpointQuantity: 1,
		}
	}

	failing := mkReservation(t)
	ok1 := mkReservation(t)
	ok2 := mkReservation(t)

	ipClient := &cipmocks.Client{}
	ipClient.On("GetIPAddressUsage", mock.Anything).Return(cip.AddressUsage{}, nil)

	// The first reservation errors; the others return exactly the expected count.
	// Each of the confirming reservations wants one address, so its single status
	// row must carry an address; a row with no IP is not an address yet.
	ipClient.On("GetIPAddressStatus", mock.Anything, failing.OrderID()).
		Return([]cip.LeaseIPStatus(nil), errors.New("transient ip operator error"))
	for _, r := range []*reservation{ok1, ok2} {
		ipClient.On("GetIPAddressStatus", mock.Anything, r.OrderID()).
			Return([]cip.LeaseIPStatus{{IP: "192.0.2.10"}}, nil)
	}

	is := &inventoryService{log: testutil.Logger(t)}
	is.clients.ip = ipClient

	state := &inventoryServiceState{
		reservations: []*reservation{failing, ok1, ok2},
	}

	res := <-is.runCheck(context.Background(), state)
	require.NoError(t, res.Error())

	out := res.Value().(runCheckResult)

	confirmed := map[string]bool{}
	for _, oid := range out.confirmedResult {
		confirmed[oid.String()] = true
	}

	require.True(t, confirmed[ok1.OrderID().String()], "reservation after the failing one must still be confirmed")
	require.True(t, confirmed[ok2.OrderID().String()], "all reservations after the failing one must still be confirmed")
}

// Test_runCheck_ConfirmsOnDistinctIPs guards the ip-lease confirmation rule.
// An ip-lease reservation is confirmed when the set of addresses the IP
// operator has brought up equals the number of LEASED_IP endpoints the order
// requested. GetIPAddressStatus returns one row per exposed port/protocol,
// not one per address, so a single address can appear on several rows. The
// check must therefore count DISTINCT addresses, not rows: counting rows makes
// an address exposed on two ports never match a request for one address (the
// reservation stays pending forever and its address is double-counted), and it
// makes one address on two ports read as two, confirming an order that asked
// for two addresses too early.
func Test_runCheck_ConfirmsOnDistinctIPs(t *testing.T) {
	type tc struct {
		name     string
		expected uint // the reservation's endpointQuantity
		status   []cip.LeaseIPStatus
		wantOK   bool
	}

	cases := []tc{
		{
			name:     "one address on two ports confirms a request for one",
			expected: 1,
			status: []cip.LeaseIPStatus{
				{Port: 80, ExternalPort: 80, ServiceName: "web", IP: "192.0.2.10", Protocol: "TCP"},
				{Port: 443, ExternalPort: 443, ServiceName: "web", IP: "192.0.2.10", Protocol: "TCP"},
			},
			wantOK: true,
		},
		{
			name:     "one address on two ports does not confirm a request for two",
			expected: 2,
			status: []cip.LeaseIPStatus{
				{Port: 80, ExternalPort: 80, ServiceName: "web", IP: "192.0.2.10", Protocol: "TCP"},
				{Port: 443, ExternalPort: 443, ServiceName: "web", IP: "192.0.2.10", Protocol: "TCP"},
			},
			wantOK: false,
		},
		{
			name:     "two distinct addresses confirm a request for two",
			expected: 2,
			status: []cip.LeaseIPStatus{
				{Port: 80, ExternalPort: 80, ServiceName: "web", IP: "192.0.2.10", Protocol: "TCP"},
				{Port: 443, ExternalPort: 443, ServiceName: "web", IP: "192.0.2.10", Protocol: "TCP"},
				{Port: 80, ExternalPort: 80, ServiceName: "web", IP: "192.0.2.11", Protocol: "TCP"},
				{Port: 443, ExternalPort: 443, ServiceName: "web", IP: "192.0.2.11", Protocol: "TCP"},
			},
			wantOK: true,
		},
		{
			name:     "a row with no address does not confirm a request for one",
			expected: 1,
			status: []cip.LeaseIPStatus{
				{Port: 80, ExternalPort: 80, ServiceName: "web", IP: "", Protocol: "TCP"},
			},
			wantOK: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			oid := testutil.OrderID(t)

			ipClient := &cipmocks.Client{}
			ipClient.On("GetIPAddressUsage", mock.Anything).Return(cip.AddressUsage{}, nil)
			ipClient.On("GetIPAddressStatus", mock.Anything, oid).Return(c.status, nil)

			is := &inventoryService{log: testutil.Logger(t)}
			is.clients.ip = ipClient

			state := &inventoryServiceState{
				reservations: []*reservation{{
					order:            oid,
					allocated:        true,
					ipsConfirmed:     false,
					endpointQuantity: c.expected,
				}},
			}

			res := <-is.runCheck(context.Background(), state)
			require.NoError(t, res.Error())

			out := res.Value().(runCheckResult)
			confirmed := false
			for _, o := range out.confirmedResult {
				if o == oid {
					confirmed = true
				}
			}
			require.Equal(t, c.wantOK, confirmed, "expected confirmation=%v", c.wantOK)
		})
	}
}
