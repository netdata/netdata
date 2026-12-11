# SPDX-License-Identifier: GPL-3.0-or-later
"""kickstart --claim-url / --claim-proxy validation tests.

They run the shipped is_valid_url() with whatever grep is first on PATH, so CI runs them on Linux (GNU grep) and
macOS (BSD grep): the validator once used an ERE that only GNU grep accepted.
"""
from pathlib import Path
import re
import subprocess
import unittest

SCRIPT = Path(__file__).resolve().parents[1] / 'kickstart.sh'
SOURCE = SCRIPT.read_text()
IS_VALID_URL = re.search(r'^is_valid_url\(\) \{\n.*?^}', SOURCE, re.M | re.S).group()


def call_site_schemes(error_code):
    return re.search(r'is_valid_url "\$\{2\}" "([^"]+)" \|\| fatal .* ' + error_code + r'$', SOURCE, re.M).group(1)


CLAIM_URL_SCHEMES = call_site_schemes('F0522')
CLAIM_PROXY_SCHEMES = call_site_schemes('F0523')

VALID_CLAIM_URLS = {
    'default': 'https://app.netdata.cloud',
    'trailing slash': 'https://app.netdata.cloud/',
    'path': 'https://netdata.example.com/cloud/api-v1',
    'http with port': 'http://netdata.example.com:8080',
    'IPv4 with port and path': 'https://192.0.2.10:443/claim',
    'IPv6 literal': 'https://[2001:db8::1]:443/x',
    'percent-encoded path': 'https://netdata.example.com/a%20b',
}

INVALID_CLAIM_URLS = {
    'empty': '',
    'no scheme': 'app.netdata.cloud',
    'unsupported scheme': 'ftp://app.netdata.cloud',
    'proxy scheme': 'socks5://app.netdata.cloud',
    'repeated scheme': 'httphttps://app.netdata.cloud',
    'space in host': 'https://app netdata.cloud',
    'space in path': 'https://app.netdata.cloud/a b',
    'tab in path': 'https://app.netdata.cloud/a\tb',
    'carriage return': 'https://app.netdata.cloud\r',
    'second line': 'https://app.netdata.cloud\nINJECTED=1',
    'second line first': 'INJECTED=1\nhttps://app.netdata.cloud',
    'invalid port': 'https://app.netdata.cloud:123456',
    'query string': 'https://app.netdata.cloud/?a=b',
    'fragment': 'https://app.netdata.cloud/#a',
    'malformed percent escape in path': 'https://app.netdata.cloud/a%zzb',
    'truncated percent escape in path': 'https://app.netdata.cloud/a%2',
}

# Values are later written to files that root-owned shell code sources, so shell syntax must never validate.
SHELL_SYNTAX = {
    'command substitution': '$(id)',
    'backticks': '`id`',
    'parameter expansion': '${IFS}',
    'double quote': '"',
    'single quote': "'",
    'backslash': '\\',
    'semicolon': ';',
    'ampersand': '&',
    'pipe': '|',
    'redirection': '>',
    'glob star': '*',
    'glob question mark': '?',
    'glob bracket': '[a]',
    'history expansion': '!',
}

VALID_CLAIM_PROXIES = {
    'http': 'http://proxy.example.com:3128',
    'https': 'https://proxy.example.com:3128',
    'socks': 'socks://proxy.example.com:1080',
    'socks5': 'socks5://proxy.example.com:1080',
    'socks5h': 'socks5h://proxy.example.com:1080',
    'user and password': 'http://user:pass@proxy.example.com:3128',
    'user only': 'http://user@proxy.example.com:3128',
    'empty password': 'http://user:@proxy.example.com:3128',
    'percent-encoded password': 'http://user:p%40ss%21%24@proxy.example.com:3128',
    'IPv6 literal': 'socks5h://user:pass@[2001:db8::1]:1080',
}

INVALID_CLAIM_PROXIES = {
    'unsupported scheme': 'ftp://proxy.example.com',
    'socks4': 'socks4://proxy.example.com:1080',
    'unencoded at sign in password': 'http://user:p@ss@proxy.example.com:3128',
    'space in password': 'http://user:pa ss@proxy.example.com:3128',
    # The ACLK proxy parser decodes '+' as a space and libcurl does not, so it must be sent as %2B.
    'plus in password': 'http://user:pa+ss@proxy.example.com:3128',
    # The ACLK proxy parser drops credentials with malformed escapes and connects without authentication.
    'malformed percent escape in password': 'http://user:pa%ZZss@proxy.example.com:3128',
    'truncated percent escape in password': 'http://user:pass%4@proxy.example.com:3128',
    'bare percent in user': 'http://us%er:pass@proxy.example.com:3128',
}


class ClaimUrlValidation(unittest.TestCase):
    def is_valid_url(self, value, schemes):
        result = subprocess.run(['sh', '-c', IS_VALID_URL + '\nis_valid_url "$1" "$2"', 'sh', value, schemes],
                                capture_output=True, text=True, check=False)
        # Any grep diagnostic means the ERE is not portable to this grep.
        self.assertEqual('', result.stderr, f'grep rejected the expression while validating {value!r}')
        self.assertIn(result.returncode, (0, 1))
        return result.returncode == 0

    def assert_validation(self, cases, schemes, expected):
        for name, value in cases.items():
            with self.subTest(name=name, value=value):
                self.assertEqual(expected, self.is_valid_url(value, schemes))

    def test_valid_claim_urls(self):
        self.assert_validation(VALID_CLAIM_URLS, CLAIM_URL_SCHEMES, True)

    def test_invalid_claim_urls(self):
        self.assert_validation(INVALID_CLAIM_URLS, CLAIM_URL_SCHEMES, False)

    def test_valid_claim_proxies(self):
        self.assert_validation(VALID_CLAIM_PROXIES, CLAIM_PROXY_SCHEMES, True)

    def test_invalid_claim_proxies(self):
        self.assert_validation(INVALID_CLAIM_PROXIES, CLAIM_PROXY_SCHEMES, False)

    def test_shell_syntax_is_rejected_in_every_url_part(self):
        templates = {
            'user': 'http://{}@proxy.example.com:3128',
            'password': 'http://user:{}@proxy.example.com:3128',
            'host': 'http://proxy{}.example.com:3128',
            'port': 'http://proxy.example.com:3128{}',
            'path': 'http://proxy.example.com:3128/{}',
        }
        cases = {f'{syntax} in {part}': template.format(value)
                 for part, template in templates.items() for syntax, value in SHELL_SYNTAX.items()}
        self.assert_validation(cases, CLAIM_PROXY_SCHEMES, False)


if __name__ == '__main__':
    unittest.main()
