package traefik_cluster_ratelimit

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/unnoo/traefik-cluster-ratelimit/internal/ip"
	"github.com/unnoo/traefik-cluster-ratelimit/internal/redis"
	"github.com/unnoo/traefik-cluster-ratelimit/internal/utils"
)

// Config the plugin configuration.
type Config struct {
	// if needed you can choose the redis db. By default we use the first (aka '0') db
	RedisDB uint `json:"redisDb,omitempty" yaml:"redisDb,omitempty"`
	// Average is the maximum rate, by default in requests/s, allowed for the given source.
	// It defaults to 0, which means no rate limiting.
	// The rate is actually defined by dividing Average by Period. So for a rate below 1req/s,
	// one needs to define a Period larger than a second.
	Average int64 `json:"average" yaml:"average"`
	// Burst is the maximum number of requests allowed to arrive in the same arbitrarily small period of time.
	// It defaults to 1.
	Burst int64 `json:"burst" yaml:"burst"`
	// Period, in combination with Average, defines the actual maximum rate, such as:
	// r = Average / Period. It defaults to a second.
	Period int64 `json:"period,omitempty" yaml:"period,omitempty"`
	// SourceCriterion defines what criterion is used to group requests as originating from a common source.
	// If several strategies are defined at the same time, an error will be raised.
	// If none are set, the default is to use the request's remote address field (as an ipStrategy).
	SourceCriterion *utils.SourceCriterion `json:"sourceCriterion,omitempty" yaml:"sourceCriterion,omitempty"`
	// BreakerThreshold is how many consecutive time a redis connection is failing before we
	// stop talking to it (default is 3)
	BreakerThreshold int64 `json:"breakerThreshold,omitempty" yaml:"breakerThreshold,omitempty"`
	// BreakerReattempt is the number of seconds to wait (after stopping to Redis) before
	// trying to talk again to Redis (default is 15)
	BreakerReattempt int64 `json:"breakerReattempt,omitempty" yaml:"breakerReattempt,omitempty"`
	// ConnectionTimeout is the read and write connection timeout to redis.
	// By default it is 2 seconds
	RedisConnectionTimeout int64 `json:"redisConnectionTimeout,omitempty" yaml:"redisConnectionTimeout,omitempty"`
	// Whitelist defines IP-based whitelisting to bypass rate limiting.
	Whitelist *WhitelistConfig `json:"whitelist,omitempty" yaml:"whitelist,omitempty"`
	// Auth defines required header authentication to enforce before rate limiting.
	// If specified, requests missing any required header will receive 401 Unauthorized.
	Auth *AuthConfig `json:"auth,omitempty" yaml:"auth,omitempty"`
}

// WhitelistConfig holds the whitelist configuration.
type WhitelistConfig struct {
	// IPs is a list of IPs (or CIDR ranges) that should bypass rate limiting.
	IPs []string `json:"ips,omitempty" yaml:"ips,omitempty"`
	// IPStrategy defines how to extract the client IP for whitelist checking.
	// If not specified, uses RemoteAddr strategy.
	IPStrategy *utils.IPStrategy `json:"ipStrategy,omitempty" yaml:"ipStrategy,omitempty"`
}

// AuthConfig holds the authentication configuration.
type AuthConfig struct {
	// RequiredHeaders is a list of header names that must be present in the request.
	// All listed headers must be present for the request to proceed.
	// Example: ["Authorization", "X-API-Key"]
	RequiredHeaders []string `json:"requiredHeaders,omitempty" yaml:"requiredHeaders,omitempty"`

	// WWWAuthenticateRealm is the realm value to include in the WWW-Authenticate response header
	// when a required header is missing. Defaults to "Restricted" if not specified.
	// Example: "API Access"
	WWWAuthenticateRealm string `json:"wwwAuthenticateRealm,omitempty" yaml:"wwwAuthenticateRealm,omitempty"`
}

// CreateConfig creates the default plugin configuration.
func CreateConfig() *Config {
	return &Config{}
}

type ClusterRateLimit struct {
	next              http.Handler
	limiter           *Limiter
	name              string
	average           int64
	burst             int64
	period            int64
	sourceMatcher     utils.SourceExtractor
	whitelistChecker  *ip.Checker
	whitelistStrategy ip.Strategy
	authConfig        *AuthConfig
}

// New created a new ClusterRateLimit plugin.
func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	// All routes must use the same trusted endpoint. Never let a CRD choose
	// the destination of the gateway's Redis credentials.
	address := os.Getenv("RATELIMIT_REDIS_ADDRESS")
	password := os.Getenv("RATELIMIT_REDIS_PASSWORD")
	allowNoAuth := os.Getenv("RATELIMIT_REDIS_ALLOW_NO_AUTH") == "true"
	if address == "" || (password == "" && !allowNoAuth) {
		return nil, fmt.Errorf("missing rate limit Redis address or password")
	}
	if config.Average < 0 {
		return nil, fmt.Errorf("average must be >=0. 0 means unlimited")
	}
	if config.Burst < 1 {
		return nil, fmt.Errorf("burst must be >=1")
	}
	if config.Period < 1 {
		config.Period = 1
	}
	if config.BreakerThreshold < 1 {
		config.BreakerThreshold = 3
	}
	if config.BreakerReattempt < 1 {
		config.BreakerReattempt = 15
	}
	if config.RedisConnectionTimeout < 1 {
		config.RedisConnectionTimeout = 2
	}

	sourceMatcher, err := utils.GetSourceExtractor(config.SourceCriterion)
	if err != nil {
		return nil, err
	}

	// Initialize whitelist checker and strategy if configured
	var whitelistChecker *ip.Checker
	var whitelistStrategy ip.Strategy
	if config.Whitelist != nil && len(config.Whitelist.IPs) > 0 {
		whitelistChecker, err = ip.NewChecker(config.Whitelist.IPs)
		if err != nil {
			return nil, fmt.Errorf("unable to create whitelist IP checker: %v", err)
		}

		// Get the IP strategy for whitelist checking
		whitelistStrategy, err = config.Whitelist.IPStrategy.Get()
		if err != nil {
			return nil, fmt.Errorf("unable to create whitelist IP strategy: %v", err)
		}
	}

	client, err := redis.NewClient(
		address,
		config.RedisDB,
		password,
		time.Duration(config.RedisConnectionTimeout)*time.Second,
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create redis client: %v", err)
	}

	// err = client.Ping()
	// if err != nil {
	// 	return nil, fmt.Errorf("error connecting to Redis: %v", err)
	// }

	return &ClusterRateLimit{
		next:              next,
		limiter:           NewLimiter(client, name, config.BreakerThreshold, config.BreakerReattempt),
		name:              name,
		average:           config.Average,
		burst:             config.Burst,
		period:            config.Period,
		sourceMatcher:     sourceMatcher,
		whitelistChecker:  whitelistChecker,
		whitelistStrategy: whitelistStrategy,
		authConfig:        config.Auth,
	}, nil
}

func (rl *ClusterRateLimit) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	// cf https://medium.com/@bingolbalihasan/redis-rate-limiting-in-go-d342bab3d930

	// Check required authentication headers FIRST
	// This happens even for whitelisted IPs (per user requirement)
	if rl.authConfig != nil && len(rl.authConfig.RequiredHeaders) > 0 {
		for _, headerName := range rl.authConfig.RequiredHeaders {
			if req.Header.Get(headerName) == "" {
				realm := rl.authConfig.WWWAuthenticateRealm
				if realm == "" {
					realm = "Restricted"
				}
				rw.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer realm=\"%s\"", realm))
				http.Error(rw, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}
	}

	// Check if the client IP is whitelisted - if so, bypass rate limiting
	if rl.whitelistChecker != nil && rl.whitelistStrategy != nil {
		// Use the configured whitelist IP extraction strategy
		clientIP := rl.whitelistStrategy.GetIP(req)
		if clientIP != "" {
			if err := rl.whitelistChecker.IsAuthorized(clientIP); err == nil {
				// IP is whitelisted, bypass rate limiting
				rl.next.ServeHTTP(rw, req)
				return
			}
		}
	}

	// average = 0 means unlimited
	if rl.average == 0 {
		rl.next.ServeHTTP(rw, req)
		return
	}

	source, _, err := rl.sourceMatcher.Extract(req)
	if err != nil {
		//logger.Error().Err(err).Msg("Could not extract source of request")
		http.Error(rw, "could not extract source of request", http.StatusInternalServerError)
		return
	}

	res, err := rl.limiter.Allow(source, Limit{
		Rate:   rl.average,
		Burst:  rl.burst,
		Period: time.Duration(rl.period) * time.Second,
	})
	if err != nil {
		rl.next.ServeHTTP(rw, req)
	} else {
		if res.Allowed <= 0 {
			retryAfter := int64(res.RetryAfter/time.Second) + 1
			rw.Header().Set("retry-after", fmt.Sprintf("%d", retryAfter))
			http.Error(rw, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
			return
		}

		rl.next.ServeHTTP(rw, req)
	}
}
