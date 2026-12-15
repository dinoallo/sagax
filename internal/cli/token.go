package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dinoallo/sagax/internal/identity"
)

// runToken implements `sagax token new`, which mints a one-time enrollment
// token without talking to the broker. Only the SHA-256 of the token is
// written to the token file; the token itself is printed once for the
// operator to hand to a user.
func runToken(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printCommandUsage(stderr, "token", "sagax token new [--ttl 24h] [--max-uses 1] [--role client|agent] [--subject NAME] [--ca ca.crt] [--out tokens.json]")
		return ExitGeneral
	}
	if args[0] != "new" {
		fmt.Fprintf(stderr, "sagax: unknown token command %q\n", args[0])
		printCommandUsage(stderr, "token", "sagax token new [--ttl 24h] [--max-uses 1] [--role client|agent] [--subject NAME] [--ca ca.crt] [--out tokens.json]")
		return ExitGeneral
	}
	fs := flag.NewFlagSet("token new", flag.ContinueOnError)
	fs.SetOutput(stderr)
	ttl := fs.Duration("ttl", envDuration("SAGAX_TOKEN_TTL", 24*time.Hour), "token lifetime")
	maxUses := fs.Int("max-uses", 1, "how many client certificates the token can issue (0 = unlimited)")
	roleFlag := fs.String("role", identity.RoleClient, "enrollment role: client (default) or agent")
	subject := fs.String("subject", defaultIdentityName(), "identity recorded with the token and used as the certificate CN (agent tokens may use globs like pve/*)")
	caFile := fs.String("ca", envString("SAGAX_CA_FILE", ""), "CA certificate; embeds its fingerprint in the token so the CLI needs no CA file")
	out := fs.String("out", "", "merge the token record into this JSON file instead of only printing it")
	fs.Usage = func() {
		printCommandUsage(stderr, "token new", "sagax token new [--ttl 24h] [--max-uses 1] [--role client|agent] [--subject NAME] [--ca ca.crt] [--out tokens.json]")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return ExitGeneral
	}
	if fs.NArg() != 0 {
		printCommandUsage(stderr, "token new", "sagax token new [--ttl 24h] [--max-uses 1] [--role client|agent] [--subject NAME] [--ca ca.crt] [--out tokens.json]")
		return ExitGeneral
	}
	if *ttl <= 0 {
		printLocalError(stderr, fmt.Errorf("--ttl must be positive"))
		return ExitGeneral
	}
	if *maxUses < 0 {
		printLocalError(stderr, fmt.Errorf("--max-uses must be zero or positive"))
		return ExitGeneral
	}
	role, err := identity.NormalizeRole(*roleFlag)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	var caPEM []byte
	if *caFile != "" {
		data, err := os.ReadFile(*caFile)
		if err != nil {
			printLocalError(stderr, fmt.Errorf("read CA file: %w", err))
			return ExitGeneral
		}
		caPEM = data
	}
	token, err := identity.NewToken(caPEM)
	if err != nil {
		printLocalError(stderr, err)
		return ExitGeneral
	}
	expires := time.Now().UTC().Add(*ttl)
	record := identity.TokenRecord{
		ID:        token.ID,
		Hash:      identity.HashSecret(token.Secret),
		Subject:   strings.TrimSpace(*subject),
		ExpiresAt: expires,
		MaxUses:   *maxUses,
	}
	if role != identity.RoleClient {
		record.Role = role
	}
	if record.Subject == "" {
		record.Subject = token.ID
	}
	if *out != "" {
		if err := mergeTokenRecord(*out, record); err != nil {
			printLocalError(stderr, err)
			return ExitGeneral
		}
	}
	fmt.Fprintf(stdout, "token:    %s\n", token.String())
	fmt.Fprintf(stdout, "id:       %s\n", token.ID)
	fmt.Fprintf(stdout, "hash:     %s\n", record.Hash)
	fmt.Fprintf(stdout, "subject:  %s\n", record.Subject)
	fmt.Fprintf(stdout, "role:     %s\n", role)
	fmt.Fprintf(stdout, "expires:  %s\n", expires.Format(time.RFC3339))
	fmt.Fprintf(stdout, "max_uses: %d\n", record.MaxUses)
	if len(token.CAPin) > 0 {
		fmt.Fprintln(stdout, "ca_pin:   embedded")
	}
	if role == identity.RoleAgent {
		fmt.Fprintf(stderr, "sagax: hand this agent enrollment token to the VM/host; it expires at %s\n", expires.Format(time.RFC3339))
	} else {
		fmt.Fprintf(stderr, "sagax: hand this token to the user; it expires at %s\n", expires.Format(time.RFC3339))
	}
	if *out != "" {
		fmt.Fprintf(stderr, "sagax: token record written to %s\n", *out)
	}
	return ExitSuccess
}

func mergeTokenRecord(path string, record identity.TokenRecord) error {
	tf := identity.TokenFile{}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &tf); err != nil {
			return fmt.Errorf("parse token file %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	replaced := false
	for i := range tf.Tokens {
		if tf.Tokens[i].ID == record.ID {
			tf.Tokens[i] = record
			replaced = true
			break
		}
	}
	if !replaced {
		tf.Tokens = append(tf.Tokens, record)
	}
	data, err := json.MarshalIndent(tf, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Clean(path), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write token file: %w", err)
	}
	return nil
}

var _ io.Writer = os.Stdout
