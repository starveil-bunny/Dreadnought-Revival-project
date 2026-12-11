// The pre-redesign dashboard (/admin/classic): bosses, hunters, waves,
// custom modes, maps and rotation live there until they are ported.
(() => {
  Admin.page({
    id: 'classic', title: 'Classic dashboard', group: 'Game', order: 90,
    html: `<section class="panel"><h2>Classic dashboard</h2><p><a href="/admin/classic" target="_blank" rel="noopener">Bosses, hunters, waves, custom modes, maps, rotation</a></p></section>`,
  });
})();
