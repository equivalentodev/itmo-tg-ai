package storage

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"itmo-tg-ai/internal/trace"
)

func (s *Store) SaveTrace(ctx context.Context, t trace.Trace) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO agent_traces(id, request_id, actor_id, started_at)
			VALUES ($1,$2,$3,$4) ON CONFLICT DO NOTHING`, t.ID, t.RequestID, t.ActorID, t.Started)
		if err != nil {
			return err
		}
		for _, span := range t.Spans {
			_, err = tx.Exec(ctx, `INSERT INTO agent_spans(trace_id,id,parent_id,started_at,finished_at,
				component,operation,status,tool_name,model_name,input_tokens,output_tokens,error_code,route,confidence)
				VALUES($1,$2,NULLIF($3,'')::uuid,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,0),NULLIF($12,0),$13,$14,$15)
				ON CONFLICT DO NOTHING`, t.ID, span.ID, span.Parent, span.Started, span.Finished,
				span.Component, span.Operation, span.Status, span.Tool, span.Model, span.InputTokens, span.OutputTokens, span.Code, span.Route, span.Confidence)
			if err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) GetTrace(ctx context.Context, actor int64, id string) (trace.Trace, bool, error) {
	var t trace.Trace
	err := s.pool.QueryRow(ctx, `SELECT id::text,request_id,actor_id,started_at FROM agent_traces
		WHERE actor_id=$1 AND ($2='last' OR id::text=$2) ORDER BY started_at DESC,id LIMIT 1`, actor, id).
		Scan(&t.ID, &t.RequestID, &t.ActorID, &t.Started)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text,COALESCE(parent_id::text,''),started_at,finished_at,
		component,operation,status,tool_name,model_name,COALESCE(input_tokens,0),COALESCE(output_tokens,0),error_code,route,confidence
		FROM agent_spans WHERE trace_id=$1 ORDER BY started_at,id`, t.ID)
	if err != nil {
		return t, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var p trace.Span
		if err := rows.Scan(&p.ID, &p.Parent, &p.Started, &p.Finished, &p.Component, &p.Operation,
			&p.Status, &p.Tool, &p.Model, &p.InputTokens, &p.OutputTokens, &p.Code, &p.Route, &p.Confidence); err != nil {
			return t, false, err
		}
		t.Spans = append(t.Spans, p)
	}
	return t, true, rows.Err()
}
