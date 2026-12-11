package web

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/abyshergill/EDS_Database_Management/go-implementation/internal/store"
)

const usersPageSize = 20

var validUsername = regexp.MustCompile(`^[\w.@+-]+$`)

func (s *Server) loadUser(w http.ResponseWriter, r *http.Request) *store.User {
	id, ok := pathID(r)
	if !ok {
		s.notFound(w, r)
		return nil
	}
	u, err := s.store.UserByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return nil
	}
	if err != nil {
		s.serverError(w, r, err)
		return nil
	}
	return u
}

func (s *Server) userList(w http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	users, page, err := s.store.ListUsers(r.Context(), query, r.URL.Query().Get("page"), usersPageSize)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "user_list", "users", struct {
		Users []*store.User
		Page  store.Page
		Query string
	}{users, page, query})
}

// readProfile validates the fields shared by the create and edit forms.
func (s *Server) readProfile(r *http.Request, u *store.User, f *form) {
	u.Username = strings.TrimSpace(r.PostFormValue("username"))
	u.FirstName = strings.TrimSpace(r.PostFormValue("first_name"))
	u.LastName = strings.TrimSpace(r.PostFormValue("last_name"))
	u.Email = strings.TrimSpace(r.PostFormValue("email"))
	u.IsAdmin = r.PostFormValue("is_admin") != ""
	f.Values["username"], f.Values["first_name"], f.Values["last_name"], f.Values["email"] = u.Username, u.FirstName, u.LastName, u.Email
	f.Checked["is_admin"] = u.IsAdmin

	switch {
	case u.Username == "":
		f.add("username", "This field is required.")
	case utf8.RuneCountInString(u.Username) > 150:
		f.add("username", "Ensure this value has at most 150 characters.")
	case !validUsername.MatchString(u.Username):
		f.add("username", "Enter a valid username. This value may contain only letters, numbers, and @/./+/-/_ characters.")
	default:
		taken, err := s.store.UsernameTaken(r.Context(), u.Username, u.ID)
		if err != nil || taken {
			f.add("username", "A user with that username already exists.")
		}
	}
	for field, v := range map[string]string{"first_name": u.FirstName, "last_name": u.LastName} {
		if utf8.RuneCountInString(v) > 150 {
			f.add(field, "Ensure this value has at most 150 characters.")
		}
	}
	if u.Email != "" {
		if a, err := mail.ParseAddress(u.Email); err != nil || a.Address != u.Email || len(u.Email) > 254 {
			f.add("email", "Enter a valid email address.")
		}
	}
}

func (s *Server) userCreate(w http.ResponseWriter, r *http.Request) {
	f := newForm()
	if r.Method == http.MethodPost {
		u := &store.User{IsActive: true}
		s.readProfile(r, u, f)
		p1, p2 := r.PostFormValue("password1"), r.PostFormValue("password2")
		validatePasswordPair(f, u, p1, p2, "password1", "password2")
		if f.Valid() {
			if err := s.store.CreateUser(r.Context(), u, p1); err != nil {
				s.serverError(w, r, err)
				return
			}
			slog.Info("user created", "username", u.Username, "by", userFrom(r).Username, "admin", u.IsAdmin)
			s.flash(r, "success", fmt.Sprintf("Account “%s” created.", u.Username))
			http.Redirect(w, r, "/users/", http.StatusFound)
			return
		}
	}
	s.render(w, r, http.StatusOK, "user_form", "users", struct {
		Form   *form
		Target *store.User
		IsNew  bool
	}{f, nil, true})
}

func (s *Server) userUpdate(w http.ResponseWriter, r *http.Request) {
	target := s.loadUser(w, r)
	if target == nil {
		return
	}
	me := userFrom(r)
	f := newForm()
	f.Values["username"], f.Values["first_name"], f.Values["last_name"], f.Values["email"] =
		target.Username, target.FirstName, target.LastName, target.Email
	f.Checked["is_admin"], f.Checked["is_active"] = target.IsAdmin, target.IsActive
	if r.Method == http.MethodPost {
		edited := *target
		s.readProfile(r, &edited, f)
		edited.IsActive = r.PostFormValue("is_active") != ""
		f.Checked["is_active"] = edited.IsActive
		if edited.ID == me.ID {
			if !edited.IsAdmin {
				f.add("", "You cannot remove your own administrator rights.")
			}
			if !edited.IsActive {
				f.add("", "You cannot deactivate your own account.")
			}
		}
		if f.Valid() {
			if err := s.store.UpdateUser(r.Context(), &edited); err != nil {
				s.serverError(w, r, err)
				return
			}
			slog.Info("user updated", "username", edited.Username, "by", me.Username,
				"admin", edited.IsAdmin, "active", edited.IsActive)
			s.flash(r, "success", fmt.Sprintf("Account “%s” updated.", edited.Username))
			http.Redirect(w, r, "/users/", http.StatusFound)
			return
		}
	}
	s.render(w, r, http.StatusOK, "user_form", "users", struct {
		Form   *form
		Target *store.User
		IsNew  bool
	}{f, target, false})
}

func (s *Server) userSetPassword(w http.ResponseWriter, r *http.Request) {
	target := s.loadUser(w, r)
	if target == nil {
		return
	}
	f := newForm()
	if r.Method == http.MethodPost {
		p1, p2 := r.PostFormValue("new_password1"), r.PostFormValue("new_password2")
		validateNewPassword(f, target, p1, p2)
		if f.Valid() {
			keep := ""
			if target.ID == userFrom(r).ID {
				keep = store.HashToken(sessionFrom(r))
			}
			if err := s.store.SetPassword(r.Context(), target.ID, p1, false, keep); err != nil {
				s.serverError(w, r, err)
				return
			}
			slog.Info("password reset", "username", target.Username, "by", userFrom(r).Username)
			s.flash(r, "success", fmt.Sprintf("Password for “%s” has been reset.", target.Username))
			http.Redirect(w, r, "/users/", http.StatusFound)
			return
		}
	}
	s.render(w, r, http.StatusOK, "user_password", "users", struct {
		Form   *form
		Target *store.User
	}{f, target})
}

func (s *Server) userDelete(w http.ResponseWriter, r *http.Request) {
	target := s.loadUser(w, r)
	if target == nil {
		return
	}
	me := userFrom(r)
	if target.ID == me.ID {
		s.flash(r, "danger", "You cannot delete your own account.")
		http.Redirect(w, r, "/users/", http.StatusFound)
		return
	}
	if err := s.store.DeleteUser(r.Context(), target.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	slog.Info("user deleted", "username", target.Username, "by", me.Username)
	s.flash(r, "success", fmt.Sprintf("Account “%s” deleted.", target.Username))
	http.Redirect(w, r, "/users/", http.StatusFound)
}
