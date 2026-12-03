package mongodb

import (
	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/platform/shellclass"
)

// plainStages are the aggregation stages that name no other namespace and
// grant nothing; any stage not listed here or in stage is opaque.
var plainStages = map[string]bool{
	"$addFields": true, "$bucket": true, "$bucketAuto": true, "$collStats": true, "$count": true, "$densify": true,
	"$documents": true, "$fill": true, "$geoNear": true, "$group": true, "$indexStats": true, "$limit": true,
	"$listSearchIndexes": true, "$match": true, "$planCacheStats": true, "$project": true, "$redact": true,
	"$replaceRoot": true, "$replaceWith": true, "$sample": true, "$search": true, "$searchMeta": true, "$set": true,
	"$setWindowFields": true, "$skip": true, "$sort": true, "$sortByCount": true, "$unset": true, "$unwind": true,
	"$vectorSearch": true,
}

// pipeline classifies the stages of the pipeline array v (missing: none).
func (c *classification) pipeline(v bsoncore.Value) {
	c.documents(v, func(stage bsoncore.Document) {
		elems, err := stage.Elements()
		if err != nil {
			c.opaque()
		}
		for _, e := range elems {
			c.stage(e.Key(), e.Value())
		}
	})
}

// stage classifies one stage: $out and $merge write their target; $lookup,
// $graphLookup and $unionWith read theirs (sub-pipelines and $facet
// included); session and operation listings are privilege; a change stream
// of a whole database or cluster is opaque (its collections are not named).
func (c *classification) stage(name string, v bsoncore.Value) {
	switch name {
	case "$out":
		c.add(shellclass.Write)
		c.target(v, true)
	case "$merge":
		c.merge(v)
	case "$lookup":
		c.lookup(v)
	case "$graphLookup":
		c.graphLookup(v)
	case "$unionWith":
		c.unionWith(v)
	case "$facet":
		c.facet(v)
	case "$currentOp", "$listSessions", "$listLocalSessions":
		c.add(shellclass.Privilege)
	case "$changeStream":
		c.changeStream()
	default:
		c.plain(name)
	}
}

// merge writes the into target; a whenMatched pipeline goes through the
// stage rules like any other pipeline.
func (c *classification) merge(v bsoncore.Value) {
	c.add(shellclass.Write)
	if d, ok := v.DocumentOK(); ok {
		v = field(d, "into")
		if wm := field(d, "whenMatched"); wm.Type == bsoncore.TypeArray {
			c.pipeline(wm)
		}
	}
	c.target(v, true)
}

func (c *classification) graphLookup(v bsoncore.Value) {
	d, ok := v.DocumentOK()
	if !ok {
		c.opaque()
		return
	}
	c.target(field(d, "from"), false)
}

func (c *classification) changeStream() {
	if c.dbLevel {
		c.opaque()
	}
}

func (c *classification) plain(stage string) {
	if !plainStages[stage] {
		c.opaque()
	}
}

// target adds the collection v names: a string in $db, or {db, coll} with db
// defaulting to $db.
func (c *classification) target(v bsoncore.Value, write bool) {
	if v.Type == bsoncore.TypeString {
		c.collection(v, write)
		return
	}
	d, ok := v.DocumentOK()
	if !ok {
		c.opaque()
		return
	}
	db := c.db
	if dv := field(d, "db"); dv.Type != 0 {
		if db, ok = dv.StringValueOK(); !ok {
			c.opaque()
			return
		}
	}
	coll, ok := field(d, "coll").StringValueOK()
	if !ok {
		c.opaque()
		return
	}
	c.namespace(db, coll, write)
}

// lookup reads the from collection (optional with a pipeline) and the
// sub-pipeline of a $lookup.
func (c *classification) lookup(v bsoncore.Value) {
	d, ok := v.DocumentOK()
	if !ok {
		c.opaque()
		return
	}
	if from := field(d, "from"); from.Type != 0 {
		c.target(from, false)
	}
	c.pipeline(field(d, "pipeline"))
}

// unionWith reads a collection name, or {coll, pipeline}.
func (c *classification) unionWith(v bsoncore.Value) {
	if v.Type == bsoncore.TypeString {
		c.collection(v, false)
		return
	}
	d, ok := v.DocumentOK()
	if !ok {
		c.opaque()
		return
	}
	if coll := field(d, "coll"); coll.Type != 0 {
		c.collection(coll, false)
	}
	c.pipeline(field(d, "pipeline"))
}

// facet reads each sub-pipeline of a $facet.
func (c *classification) facet(v bsoncore.Value) {
	d, ok := v.DocumentOK()
	if !ok {
		c.opaque()
		return
	}
	elems, err := d.Elements()
	if err != nil {
		c.opaque()
	}
	for _, e := range elems {
		if e.Value().Type != bsoncore.TypeArray {
			c.opaque()
			continue
		}
		c.pipeline(e.Value())
	}
}
