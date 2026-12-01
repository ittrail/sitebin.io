package sitebinstorage

import "github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"

var _ caddyfile.Unmarshaler = (*Storage)(nil)

// UnmarshalCaddyfile reads the global option
//
//	storage sitebin {
//		root    /data/caddy
//		backend http://127.0.0.1:9000
//		token   {env.SITEBIN_STORAGE_TOKEN}
//	}
//
// Each subdirective takes exactly one value, once. root and backend are
// checked as Validate checks them, so the adapter refuses a bad one; the
// token stays as written (a placeholder Provision resolves) and is never
// repeated in an error.
func (s *Storage) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next() // the module's name
	if d.NextArg() {
		return d.ArgErr()
	}
	seen := map[string]bool{}
	for d.NextBlock(0) {
		sub := d.Val()
		var v string
		if !d.AllArgs(&v) {
			return d.ArgErr()
		}
		if seen[sub] {
			return d.Errf("%s is given twice", sub)
		}
		seen[sub] = true
		switch sub {
		case "root":
			if err := checkRoot(v); err != nil {
				return d.Err(err.Error())
			}
			s.Root = v
		case "backend":
			if err := checkBackend(v); err != nil {
				return d.Err(err.Error())
			}
			s.Backend = v
		case "token":
			s.Token = v
		default:
			return d.Errf("unknown subdirective %q", sub)
		}
	}
	return nil
}
