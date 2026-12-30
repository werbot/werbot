<script lang="ts">
	// whole and wrapped: an owner types this name, and a phone shows no title
	let { name }: { name: string } = $props();
</script>

<p><bdi>{name}</bdi></p>

<style>
	p {
		margin: 0;
		overflow-wrap: anywhere;
		font-weight: 600;
	}
</style>
