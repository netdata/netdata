This directory contains templates used to generate the `integrations.js` file.

Templating is done using Jinja2 as a templating engine. Full documentation
can be found at https://jinja.palletsprojects.com/en/ (the ‘Template
Designer Documentation’ is the relevant part for people looking to
edit the templates, it’s not linked directly here to avoid embedding
version numbers in the links).

The particular instance of Jinja2 used has the following configuration
differences from the defaults:

- Any instances of curly braces in are replaced with square brackets
  (so instead of `{{ variable }}`, the syntax used here is `[[ variable
  ]]`. This is done so that templating commands for the frontend can be
  included without having to do any special escaping for them.
- `trim_blocks` and `lstrip_blocks` are both enabled, meaning that
  the first newline after a block will be _removed_, as will any leading
  whitespace on the same line as a block.
- A value placed inside a quoted attribute of a frontend marker goes
  through the `markdoc_attribute` filter, which escapes `\` and `"`
  (`{% details summary="[[ title | markdoc_attribute ]]" %}`).
- Each section renders twice: with `clean` false for `integrations.js`,
  which the dashboard renders with Markdoc (raw HTML shows as literal
  text) and the integration pages are written from, and with `clean` true
  for `integrations.json`. Write HTML in the clean branch only and the
  Markdoc form in the rich branch; `markdoc_to_page` in
  `integrations/markdoc_dialect.py` turns the Markdoc forms back into the
  HTML of the pages: `{% details %}` folding markers, an anchored heading
  `##### NAME {% #ID %}` (`<a id="ID"></a>` on the clean branch), and the
  `table_code_cell(clean)` filter for a code cell of a Prometheus profile
  metric table.

Most markdown templates correspond to the key of the same name in the
integrations objects in that file. Those templates get passed the
integration data using the name `entry`, plus the composed related
resource data using the name `rel_res`.

The `setup` section is a special case and is selected by integration
type in `gen_integrations.py`:

- `setup-generic.md` for the generic integration path
- `setup-logs.md` for logs integrations
- `setup-secretstore.md` for secretstore integrations
- `setup-service_discovery.md` for service discovery integrations

The `integrations.js` template is used to compose the final file. It gets
passed the JSON-formatted category, integration, stock alert and context owner
data using the names `categories`, `integrations`, `alerts` and `contexts`
respectively.
