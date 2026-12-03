package main

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/igor/trackmate/internal/telegram"
)

func TestPollTelegramUpdatesAcceptsNewSequenceAfterIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var offsets, handled []int64
		poll := func(_ context.Context, offset int64) ([]telegram.Update, error) {
			offsets = append(offsets, offset)
			switch len(offsets) {
			case 1:
				return []telegram.Update{{UpdateID: 800}}, nil
			case 2:
				time.Sleep(23 * time.Hour)
			case 3:
				time.Sleep(time.Hour)
			case 4:
				time.Sleep(6 * 24 * time.Hour)
			case 5:
				// getUpdates considers any ID below the supplied offset confirmed.
				if offset <= 12 {
					return []telegram.Update{{UpdateID: 12}}, nil
				}
			default:
				return nil, context.Canceled
			}
			return nil, nil
		}
		err := pollTelegramUpdates(t.Context(), slog.Default(), poll, func(_ context.Context, update telegram.Update) error {
			handled = append(handled, update.UpdateID)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(handled, []int64{800, 12}) {
			t.Fatalf("handled = %v, want [800 12] (requested offsets: %v)", handled, offsets)
		}
		if !reflect.DeepEqual(offsets, []int64{0, 801, 801, 0, 0, 13}) {
			t.Fatalf("requested offsets = %v, want [0 801 801 0 0 13]", offsets)
		}
	})
}

func TestProcessUpdatesAdvancesOffsetOnlyAfterSuccess(t *testing.T) {
	wantErr := errors.New("temporary storage failure")
	var handled []int64
	offset, err := processUpdates(context.Background(), 10, []telegram.Update{
		{UpdateID: 10},
		{UpdateID: 11},
		{UpdateID: 12},
	}, func(_ context.Context, update telegram.Update) error {
		handled = append(handled, update.UpdateID)
		if update.UpdateID == 11 {
			return wantErr
		}
		return nil
	})

	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want %v", err, wantErr)
	}
	if offset != 11 {
		t.Fatalf("offset = %d, want 11", offset)
	}
	if !reflect.DeepEqual(handled, []int64{10, 11}) {
		t.Fatalf("handled = %v, want [10 11]", handled)
	}
}

func TestProcessUpdatesSkipsAlreadyAcknowledgedUpdates(t *testing.T) {
	var handled []int64
	offset, err := processUpdates(context.Background(), 12, []telegram.Update{
		{UpdateID: 10},
		{UpdateID: 11},
		{UpdateID: 12},
	}, func(_ context.Context, update telegram.Update) error {
		handled = append(handled, update.UpdateID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if offset != 13 {
		t.Fatalf("offset = %d, want 13", offset)
	}
	if !reflect.DeepEqual(handled, []int64{12}) {
		t.Fatalf("handled = %v, want [12]", handled)
	}
}
