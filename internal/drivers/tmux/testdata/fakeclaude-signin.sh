#!/bin/sh
# fakeclaude-signin.sh — a stand-in for the agent CLI's sign-in surface, for the
# live sign-in tests (muster #617). It answers only the three things the driver
# reads: `auth login`, `auth status --json` and the throwaway `-p` proof run.
#
# State lives under $FIXTURE_ROOT/$FIXTURE_CONTEXT. Both are injected into the
# sessions' environment by the test, so a run OUTSIDE the service (no
# FIXTURE_CONTEXT) reads a different context and is signed out — the shape the
# Keychain/login-context split has on a real machine.
#
# The fixture never opens a browser and never turns bracketed paste on. Every
# run of `auth logout` writes a tripwire file; the tests assert it never exists.

set -u

root="${FIXTURE_ROOT:?the fixture needs FIXTURE_ROOT}"
ctx="${FIXTURE_CONTEXT:-default}"
d="$root/$ctx"
mkdir -p "$d" 2>/dev/null || true

# A token or key in the environment carries a login of its own, exactly as the
# measured CLI reports it.
if [ -n "${ANTHROPIC_API_KEY:-}" ] || [ -n "${ANTHROPIC_AUTH_TOKEN:-}" ] || [ -n "${CLAUDE_CODE_OAUTH_TOKEN:-}" ]; then
	shadowed=1
else
	shadowed=0
fi

case "${1:-}" in
auth)
	case "${2:-}" in
	login)
		# A per-run address, so two attempts never print the same one.
		printf 'Open https://claude.ai/oauth/authorize?code=true&client=%s&nonce=%s\n' \
			"$ctx" "$$-$(date +%s 2>/dev/null || echo 0)"
		printf 'Paste the code: '
		IFS= read -r code || exit 1
		: > "$d/got-code"
		case "$code" in
		again*)
			# muster #617: a code the page marked as needing another try asks
			# again, so the attempt stays pending across two PUTs.
			printf '\nThat code was not accepted; ask again.\nPaste the code: '
			IFS= read -r code || exit 1
			;;
		esac
		if [ "$code" = "ABCD-1234#WXYZ-5678" ]; then
			printf '\nSigned in.\n'
			: > "$d/signed-in"
			exit 0
		fi
		printf '\nThat code was not accepted.\n'
		exit 1
		;;
	status)
		if [ "$shadowed" = 1 ]; then
			printf '{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}\n'
			exit 0
		fi
		if [ -f "$d/signed-in" ]; then
			printf '{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","email":"person@example.invalid","subscriptionType":"max"}\n'
			exit 0
		fi
		printf '{"loggedIn":false,"authMethod":"","apiProvider":""}\n'
		exit 1
		;;
	logout)
		# Signing out is #628. If this lane ever runs it, the tripwire says so.
		: > "$root/tripwire"
		printf 'Signed out.\n'
		exit 0
		;;
	*)
		exit 2
		;;
	esac
	;;
-p)
	: > "$d/proof-ran"
	if [ "${FIXTURE_PROOF:-}" = "fail" ]; then
		printf 'I could not answer.\n'
		exit 1
	fi
	if [ "$shadowed" = 0 ] && [ -f "$d/signed-in" ]; then
		printf 'ok\n'
		exit 0
	fi
	printf 'You are not signed in.\n'
	exit 1
	;;
*)
	exit 2
	;;
esac
