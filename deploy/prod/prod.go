package prod

import "embed"

//go:embed */compose.yml */Caddyfile */.env.example monitor/extended.yml
var Files embed.FS
