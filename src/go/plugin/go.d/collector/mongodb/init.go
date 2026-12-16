// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

func (c *Collector) initDatabaseSelector() error {
	if c.Databases.Empty() {
		return nil
	}

	selector, err := c.Databases.Parse()
	if err != nil {
		return err
	}
	c.dbSelector = selector

	return nil
}
