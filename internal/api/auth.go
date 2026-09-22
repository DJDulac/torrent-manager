package api

import (
	"errors"
	"net/http"

	"github.com/sblah/torrent-manager/internal/auth"
)

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	input, err := decode[struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}](r, 8<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if err := s.Auth.Login(r.Context(), w, r, input.Username, input.Password); err != nil {
		if errors.Is(err, auth.ErrBadPassword) || errors.Is(err, auth.ErrRateLimited) {
			s.Log.Warn().
				Str("ip", auth.ClientIP(r, s.Config.Server.TrustedProxies)).
				Str("username", input.Username).
				Err(err).Msg("login failed")
		}
		s.failErr(w, r, err)
		return
	}
	s.Log.Info().Str("username", input.Username).Msg("login succeeded")
	s.ok(w, r, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.Auth.Logout(r.Context(), w, r); err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.Auth.Authenticate(r.Context(), r)
	if err != nil {
		s.fail(w, r, http.StatusUnauthorized, "unauthenticated", "no live session", nil)
		return
	}
	s.ok(w, r, http.StatusOK, sess)
}

// handleAuthStatus tells the login page whether an account exists at all,
// so a fresh install shows a setup hint rather than a form nothing can
// satisfy.
func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	has, err := s.Store.HasUser(r.Context())
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	s.ok(w, r, http.StatusOK, map[string]any{
		"account_configured": has,
		"hint":               "run: tm user set-password",
	})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	input, err := decode[struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}](r, 8<<10)
	if err != nil {
		s.failErr(w, r, err)
		return
	}
	if err := s.Auth.ChangePassword(r.Context(), input.Current, input.New); err != nil {
		s.failErr(w, r, err)
		return
	}
	// Changing the password ends every session, including this one.
	s.Log.Info().Msg("password changed; all sessions revoked")
	s.ok(w, r, http.StatusOK, map[string]string{"status": "changed"})
}
