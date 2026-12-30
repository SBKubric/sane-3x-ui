//go:build fleet_descriptor_handoff

package descriptorhandoff_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/feed/handoff"
)

func TestDescriptorHTTPKeepsIndependentFragmentAfterExactStoreMiss(t *testing.T) {
	for _, tc := range []struct{ missing, keep string }{{"A", clientB}, {"B", clientA}} {
		for _, mode := range []string{"raw", "base64"} {
			t.Run(tc.missing+"/"+mode, func(t *testing.T) {
				x := newJointHTTP(t)
				a, b := x.provisioned(x.pub, "A"), x.provisioned(x.pub, "B")
				delete(x.fragments.records, x.provisioned(x.pub, tc.missing))
				want := tc.keep + "\n"
				if mode == "base64" {
					want = base64.StdEncoding.EncodeToString([]byte(want))
				}
				wantVLESS(t, deliveryResponse(x.handler(mode == "base64")), want)
				if !slices.Equal(x.fragments.lookups, []handoff.FragmentKey{a, b}) ||
					x.owner.reads != 1 || !slices.Equal(x.publications.lookups, []handoff.PublicationKey{x.pub}) {
					t.Fatal("expected both exact lookups once, with the original owner and publication")
				}
			})
		}
	}
}

func TestDescriptorHTTPMissingFragmentsDoNotSubstituteOrEmitHeader(t *testing.T) {
	for _, selected := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit_country=%t", selected), func(t *testing.T) {
			x := newJointHTTP(t)
			a := x.provisioned(x.pub, "A")
			delete(x.fragments.records, a)
			country := ""
			want := []handoff.FragmentKey{a}
			if selected {
				country = x.j.current("A").VerifiedCountry
				if country == "" || x.j.current("B").VerifiedCountry == country {
					t.Fatal("fixture must distinguish the selected scope from B")
				}
			} else {
				b := x.provisioned(x.pub, "B")
				delete(x.fragments.records, b)
				want = append(want, b)
			}
			wantUnavailable(t, deliveryResponse(fragmentTestHandler(x, &x.fragments, country)), "UNAVAILABLE")
			if !slices.Equal(x.fragments.lookups, want) {
				t.Fatal("searched outside the projected entries or retried a missing fragment")
			}
		})
	}
}

type fragmentReadFunc func(context.Context, handoff.FragmentKey) (handoff.Fragment, error)

func (f fragmentReadFunc) ReadVerified(ctx context.Context, key handoff.FragmentKey) (handoff.Fragment, error) {
	return f(ctx, key)
}

func fragmentTestHandler(x *jointHTTP, source handoff.FragmentSource, country string) http.Handler {
	return handoff.New(handoff.Config{
		Authenticator: httpJointAuth{x.j}, Owner: &x.owner, Publication: &x.publications, Fragments: source,
		Query: feed.Query{Representation: representation, Protocols: []string{"VLESS"}, Country: country},
		Now:   func() time.Time { return x.j.authority.Context.Now },
	})
}

func TestDescriptorHTTPRejectsFragmentFailuresOtherThanExactMiss(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result func(handoff.Fragment) (handoff.Fragment, error)
	}{
		{"store_error", func(handoff.Fragment) (handoff.Fragment, error) {
			return handoff.Fragment{}, errors.New("store offline")
		}},
		{"scope_denied", func(handoff.Fragment) (handoff.Fragment, error) { return handoff.Fragment{}, feed.ErrScopeDenied }},
		{"wrapped_unavailable", func(handoff.Fragment) (handoff.Fragment, error) {
			return handoff.Fragment{}, fmt.Errorf("store error: %w", feed.ErrUnavailable)
		}},
		{"miss_with_key", func(f handoff.Fragment) (handoff.Fragment, error) {
			f.ClientEntry = ""
			return f, feed.ErrUnavailable
		}},
		{"miss_with_content", func(f handoff.Fragment) (handoff.Fragment, error) {
			return handoff.Fragment{ClientEntry: f.ClientEntry}, feed.ErrUnavailable
		}},
		{"empty_success", func(f handoff.Fragment) (handoff.Fragment, error) {
			f.ClientEntry = ""
			return f, nil
		}},
		{"invalid_content", func(f handoff.Fragment) (handoff.Fragment, error) {
			f.ClientEntry = "not-a-client-fragment"
			return f, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newJointHTTP(t)
			b := x.provisioned(x.pub, "B")
			source := fragmentReadFunc(func(ctx context.Context, key handoff.FragmentKey) (handoff.Fragment, error) {
				f, err := x.fragments.ReadVerified(ctx, key)
				if err != nil || key != b {
					return f, err
				}
				return tc.result(f)
			})
			wantUnavailable(t, deliveryResponse(fragmentTestHandler(x, source, "")), "UNAVAILABLE")
			if !slices.Equal(x.fragments.lookups, []handoff.FragmentKey{x.provisioned(x.pub, "A"), b}) {
				t.Fatal("test must resolve A before the failure on B")
			}
		})
	}
	t.Run("nil_source", func(t *testing.T) {
		x := newJointHTTP(t)
		wantUnavailable(t, deliveryResponse(fragmentTestHandler(x, nil, "")), "UNAVAILABLE")
	})
}
