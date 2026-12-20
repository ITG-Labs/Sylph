package store

import "context"

const userTrafficDays = 30

func (s *Store) UserDailyTraffic(ctx context.Context, userID int64, days int) ([]DayTraffic, error) {
	if days <= 0 {
		days = userTrafficDays
	}
	rows, err := s.pool.Query(ctx,
		`WITH today AS (SELECT (now() AT TIME ZONE $2)::date AS d),
		 days AS (SELECT (today.d - g)::date AS day FROM today, generate_series(0, $3::int - 1) g),
		 t AS (SELECT td.day, sum(td.bytes_up) AS up, sum(td.bytes_down) AS down
		       FROM traffic_daily td, today
		       WHERE td.user_id = $1 AND td.day > today.d - $3::int
		       GROUP BY td.day)
		 SELECT to_char(days.day, 'YYYY-MM-DD'),
		        LEAST(COALESCE(t.up, 0), 9223372036854775807)::bigint,
		        LEAST(COALESCE(t.down, 0), 9223372036854775807)::bigint
		 FROM days LEFT JOIN t ON t.day = days.day ORDER BY days.day`,
		userID, s.statsTZ, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DayTraffic, 0, days)
	for rows.Next() {
		var d DayTraffic
		if err := rows.Scan(&d.Day, &d.Up, &d.Down); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
