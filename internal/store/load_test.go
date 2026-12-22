package store_test

import (
	"testing"
	"time"

	"github.com/nikenesx/aura-server/internal/store"
	"github.com/nikenesx/aura-server/internal/store/storetest"
)

func TestLoadSumsUpTheWorkDone(t *testing.T) {
	e := storetest.New(t)
	start := time.Now().Add(-2 * time.Hour).Truncate(time.Minute)
	add := func(stage string, ok bool, wait, busy time.Duration, audio float64) {
		t.Helper()
		r := store.Run{AppointmentID: store.NewID(), ClinicID: e.Clinic.ID, Stage: stage, OK: ok, AudioSec: audio,
			ReadyAt: start.Add(-wait), StartedAt: start, FinishedAt: start.Add(busy)}
		if err := e.DB.RecordRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	// Two 30-minute recordings: 20 s and 30 s to transcribe, 60 s and 90 s for the card.
	add(store.StageTranscribe, true, 0, 20*time.Second, 1800)
	add(store.StageTranscribe, true, 0, 30*time.Second, 1800)
	add(store.StageCard, true, 10*time.Second, 60*time.Second, 1800)
	add(store.StageCard, true, 50*time.Second, 90*time.Second, 1800)
	add(store.StageCard, false, 0, 5*time.Second, 1800)

	l, err := e.DB.Load(ctx, 30, 7)
	if err != nil {
		t.Fatal(err)
	}
	if l.FirstRun == nil || len(l.Stages) != 2 || l.Stages[0].Stage != store.StageTranscribe || l.Stages[1].Stage != store.StageCard {
		t.Fatalf("stages %+v", l.Stages)
	}
	card := l.Stages[1]
	if card.Runs != 2 || card.Failed != 1 || card.AvgSec != 75 || card.MaxWaitSec != 50 {
		t.Fatalf("card stage %+v", card)
	}
	// 150 s of cards for 60 recorded minutes.
	if card.SecPerAudioMin != 2.5 {
		t.Fatalf("seconds per recorded minute %v", card.SecPerAudioMin)
	}
	var busy float64
	appts := 0
	for _, h := range l.Hours {
		busy += h.CardS
		appts += h.Appointments
	}
	if busy != 155 || appts != 2 || len(l.Hours) < 7*24 {
		t.Fatalf("hours: %d of them, card %v s, %d appointments", len(l.Hours), busy, appts)
	}
	if len(l.HourOfDay) != 1 || l.HourOfDay[0].MaxAppts != 2 {
		t.Fatalf("hour of day %+v", l.HourOfDay)
	}
	if len(l.Clinics) != 1 || l.Clinics[0].Appointments != 2 || l.Clinics[0].AudioMin != 60 || l.Clinics[0].PeakHourAppt != 2 {
		t.Fatalf("clinics %+v", l.Clinics)
	}
}

func TestRecordRunNeverWaitsBackwards(t *testing.T) {
	e := storetest.New(t)
	now := time.Now()
	r := store.Run{AppointmentID: store.NewID(), ClinicID: e.Clinic.ID, Stage: store.StageCard, OK: true,
		ReadyAt: now.Add(time.Minute), StartedAt: now, FinishedAt: now.Add(time.Second)}
	if err := e.DB.RecordRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	l, err := e.DB.Load(ctx, 30, 7)
	if err != nil {
		t.Fatal(err)
	}
	if l.Stages[0].MaxWaitSec != 0 {
		t.Fatalf("wait %v", l.Stages[0].MaxWaitSec)
	}
}
