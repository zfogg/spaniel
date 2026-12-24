package storage

import (
	"github.com/zfogg/spaniel/internal/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MetricAdmissionHistory is bounded by the admission limit for one stream.
// Attribute JSON stays internal; callers must never expose its values.
type MetricAdmissionHistory struct {
	StartedAtNs int64
	Series      []*model.MetricSeriesCatalog
}

func (d *DB) MetricAdmissionObservations() ([]*model.MetricAdmissionObservation, error) {
	return d.namedQuery("MetricAdmissionObservations").MetricAdmissionObservation.Find()
}

func (d *DB) ObserveMetricAdmissions(session, service, name string, now int64, limit int) (*MetricAdmissionHistory, error) {
	q := d.namedQuery("ObserveMetricAdmissions")
	// Repeated evaluations are read-only. Re-read after a racing first
	// insert so every evaluator uses the same durable baseline.
	lookup := func() ([]*model.MetricAdmissionObservation, error) {
		return q.MetricAdmissionObservation.Where(q.MetricAdmissionObservation.SessionID.Eq(session), q.MetricAdmissionObservation.ServiceName.Eq(service), q.MetricAdmissionObservation.Name.Eq(name)).Limit(1).Find()
	}
	observations, err := lookup()
	if err != nil {
		return nil, err
	}
	if len(observations) == 0 {
		obs := &model.MetricAdmissionObservation{SessionID: session, ServiceName: service, Name: name, StartedAtNs: now}
		if err := q.MetricAdmissionObservation.Clauses(clause.OnConflict{DoNothing: true}).Create(obs); err != nil {
			return nil, err
		}
		observations, err = lookup()
		if err != nil {
			return nil, err
		}
		if len(observations) == 0 {
			return nil, gorm.ErrRecordNotFound
		}
	}
	stored := observations[0]
	rows, err := q.MetricSeriesCatalog.Where(q.MetricSeriesCatalog.SessionID.Eq(session), q.MetricSeriesCatalog.ServiceName.Eq(service), q.MetricSeriesCatalog.Name.Eq(name)).Limit(limit + 1).Find()
	if err != nil {
		return nil, err
	}
	return &MetricAdmissionHistory{StartedAtNs: stored.StartedAtNs, Series: rows}, nil
}
